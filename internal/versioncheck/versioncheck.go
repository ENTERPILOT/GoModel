// Package versioncheck reports whether a newer GoModel release exists.
//
// It reads a plain-text manifest on a daily schedule and on the first
// dashboard visit of each day. The request
// carries the running version, the distribution name, an anonymous install
// identifier and, for a licensed distribution, the kind of license and a
// keyed digest of its holder; it never carries API keys, provider
// credentials, model names, prompts, or usage data.
//
// Every outbound request is jittered so gateways started together — a Helm
// rollout, a restarted docker-compose stack — do not query in lockstep.
package versioncheck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/enterpilot/gomodel/internal/httpclient"
	"github.com/enterpilot/gomodel/internal/version"
)

// maxManifestBytes bounds what a manifest response can cost us. A version
// string is a few dozen bytes; anything larger is a misconfigured origin.
const maxManifestBytes = 256

// minRefreshInterval collapses scheduled checks that land close together, so
// a reload storm cannot turn the background timer into a request loop.
//
// It deliberately does NOT apply to dashboard visits: a browser's check is
// also how a deployment is counted, and dropping it because the timer happened
// to fire a moment earlier would silently lose that. Those are bounded by the
// per-browser daily cookie, maxConcurrentBeacons, and the daily budget.
const minRefreshInterval = time.Minute

// maxConcurrentBeacons caps how many dashboard-triggered checks may be in
// flight at once. Browsers arriving together should all be counted, but they
// must not each hold an outbound connection open.
const maxConcurrentBeacons = 8

// licenseKinds are the values X-GoModel-License may carry.
var licenseKinds = []string{"paid", "trial", "beta", "none"}

// accountPattern is the only shape X-GoModel-Account may carry: a digest, so
// no free text (an organization's name, say) can leave through it.
var accountPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// DefaultURL is the public release manifest served by the GoModel website.
// The channel file ("core.txt" or "pro.txt") is appended to it.
const DefaultURL = "https://gomodel.enterpilot.io/version"

// Config configures a Checker. Zero values fall back to package defaults.
type Config struct {
	Enabled   bool
	URL       string
	App       string
	Version   string
	InstallID string
	// InstallIDFunc, when set, supplies the identifier per request instead
	// of InstallID. An Identity uses it to keep retrying its database until
	// it has confirmed which id this deployment has.
	InstallIDFunc func(context.Context) string
	// License and Account are what a licensed distribution reports about its
	// license (see ext.UpdateCheckLicense). Each is sent only when it has the
	// expected shape; core leaves both empty.
	License        string
	Account        string
	Interval       time.Duration
	Timeout        time.Duration
	MaxDailyChecks int

	// Client overrides the HTTP client, for tests.
	Client *http.Client
	// Now overrides the clock, for tests.
	Now func() time.Time
}

// Status is the snapshot the /version endpoint serves. It is safe to expose:
// it contains only release metadata.
type Status struct {
	App             string `json:"app"`
	Version         string `json:"version"`
	Latest          string `json:"latest,omitempty"`
	UpdateAvailable bool   `json:"update_available"`
	CheckedAt       string `json:"checked_at,omitempty"`
	Enabled         bool   `json:"enabled"`
}

// Checker owns the cached manifest result and the request budget.
type Checker struct {
	cfg     Config
	url     string
	edgeURL string
	// safeURL is url with credentials and query stripped, for errors and logs.
	safeURL string

	mu            sync.Mutex
	latest        string
	latestRelease string
	latestEdge    string
	requestSeq    uint64
	releaseSeq    uint64
	checkedAt     time.Time
	lastScheduled time.Time
	budgetDay     string
	budgetUsed    int
	inflight      bool
	beacons       int
}

// New builds a Checker for the given distribution. It never returns an error:
// a disabled or misconfigured check degrades to reporting the local version.
func New(cfg Config) *Checker {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 24 * time.Hour
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Second
	}
	if cfg.MaxDailyChecks <= 0 {
		cfg.MaxDailyChecks = 500
	}
	if cfg.URL == "" {
		cfg.URL = DefaultURL
	}
	if cfg.Client == nil {
		cfg.Client = httpclient.NewDownloadClient(cfg.Timeout)
	}
	manifest := manifestURL(cfg.URL, cfg.App)
	var edgeManifest string
	if isEdgeVersion(cfg.Version) {
		edgeManifest = channelURL(cfg.URL, "edge")
	}
	return &Checker{cfg: cfg, url: manifest, edgeURL: edgeManifest, safeURL: SafeURL(manifest)}
}

func (c *Checker) installID(ctx context.Context) string {
	if c.cfg.InstallIDFunc != nil {
		return c.cfg.InstallIDFunc(ctx)
	}
	return c.cfg.InstallID
}

// manifestURL appends the distribution's channel file to the configured base.
//
// The suffix goes on the URL's path, not on the end of the string: a private
// mirror may authenticate with a query parameter, and appending after it would
// produce ".../version?token=abc/core.txt", leaving the path pointing at the
// wrong file.
func manifestURL(base, app string) string {
	return channelURL(base, version.ChannelFor(app))
}

func channelURL(base, channel string) string {
	channel += ".txt"
	parsed, err := url.Parse(base)
	if err != nil {
		// Left for http.NewRequest to reject, so the operator sees the parse
		// error rather than a check that silently reads the wrong path.
		return strings.TrimRight(base, "/") + "/" + channel
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/" + channel
	return parsed.String()
}

// LeaksQueryInCleartext reports whether a configured manifest URL would put
// its query string on the wire unencrypted. A private mirror may authenticate
// with a query token, and over plain HTTP that token is readable by anything
// on the path — redacting it from logs does not help there.
//
// Reported rather than rejected: the URL is a deliberate operator choice, an
// internal mirror on a trusted network is a legitimate setup, and refusing to
// start the gateway over a non-essential update check would be a worse
// outcome than telling the operator what they have configured.
func LeaksQueryInCleartext(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return parsed.Scheme == "http" && parsed.RawQuery != ""
}

// safeURL identifies the manifest host for errors and logs without quoting
// anything an operator may have embedded in the configured URL. A private
// mirror can carry a secret in userinfo, in the query, or in the path itself,
// so only the scheme and host survive.
func SafeURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return "the configured manifest host"
	}
	return parsed.Scheme + "://" + parsed.Host
}

// Enabled reports whether outbound checks are configured.
func (c *Checker) Enabled() bool { return c != nil && c.cfg.Enabled }

// Status returns the cached result without touching the network.
func (c *Checker) Status() Status {
	if c == nil {
		return Status{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	status := Status{
		App:     c.cfg.App,
		Version: c.cfg.Version,
		Latest:  c.latest,
		Enabled: c.cfg.Enabled,
	}
	if !c.checkedAt.IsZero() {
		status.CheckedAt = c.checkedAt.UTC().Format(time.RFC3339)
		status.UpdateAvailable = IsNewer(c.cfg.Version, c.latest)
	}
	return status
}

// Run performs the background schedule until ctx is cancelled. The first
// check waits a random slice of the interval (capped at ten minutes) so a
// fleet restarting together spreads its requests out.
func (c *Checker) Run(ctx context.Context) {
	if !c.Enabled() {
		return
	}
	startup := jitter(min(c.cfg.Interval, 10*time.Minute))
	timer := time.NewTimer(startup)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		// Refresh logs its own failures.
		_, _ = c.Refresh(ctx, Beacon{})
		// +/- 10% around the interval keeps a restarted fleet from
		// re-converging on the same minute after the first check.
		timer.Reset(c.cfg.Interval - c.cfg.Interval/10 + jitter(c.cfg.Interval/5))
	}
}

// Refresh fetches the manifest and updates the cache. It returns the current
// status even when the request is throttled, out of budget, or fails, so
// callers can always answer with the local version.
func (c *Checker) Refresh(ctx context.Context, beacon Beacon) (Status, error) {
	if !c.Enabled() {
		return c.Status(), nil
	}
	dashboard := beacon.dashboard()
	seq, ok := c.reserve(dashboard)
	if !ok {
		return c.Status(), nil
	}
	defer c.release(dashboard)

	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()

	type result struct {
		version string
		err     error
	}
	releaseResult := make(chan result, 1)
	go func() {
		latest, err := c.fetch(ctx, c.url, beacon)
		releaseResult <- result{version: latest, err: err}
	}()
	var edgeResult <-chan result
	if c.edgeURL != "" {
		channel := make(chan result, 1)
		edgeResult = channel
		go func() {
			latest, err := c.fetch(ctx, c.edgeURL, beacon)
			channel <- result{version: latest, err: err}
		}()
	}
	release := <-releaseResult
	edge := result{}
	if edgeResult != nil {
		edge = <-edgeResult
	}
	if release.err == nil {
		if _, _, ok := parseVersion(release.version); !ok {
			release.err = fmt.Errorf("version manifest did not contain a version")
		}
	}
	if edge.err == nil && c.edgeURL != "" {
		if _, _, ok := parseVersion(edge.version); !ok || !isEdgeVersion(edge.version) {
			edge.err = fmt.Errorf("edge version manifest did not contain an edge version")
		}
	}
	if edge.err != nil && !errors.Is(edge.err, context.Canceled) {
		slog.Debug("edge version check failed", "error", edge.err, "host", c.safeURL)
	}
	if release.err != nil && !errors.Is(release.err, context.Canceled) {
		slog.Debug("version check failed", "error", release.err, "host", c.safeURL, "channel", version.ChannelFor(c.cfg.App))
	}
	if release.err != nil && (c.edgeURL == "" || edge.err != nil) {
		return c.Status(), release.err
	}

	now := c.cfg.Now()
	c.mu.Lock()
	if release.err == nil && seq > c.releaseSeq {
		c.latestRelease = release.version
		c.releaseSeq = seq
	}
	if edge.err == nil && c.edgeURL != "" && (c.latestEdge == "" || IsNewer(c.latestEdge, edge.version)) {
		c.latestEdge = edge.version
	}
	c.latest = chooseLatest(c.cfg.Version, c.latestRelease, c.latestEdge)
	c.checkedAt = now
	c.mu.Unlock()
	return c.Status(), nil
}

// reserve claims one slot from the daily budget, which bounds every caller,
// plus the limit that applies to this trigger: scheduled checks collapse onto
// one another, dashboard visits run concurrently up to maxConcurrentBeacons.
func (c *Checker) reserve(dashboard bool) (uint64, bool) {
	now := c.cfg.Now()
	c.mu.Lock()
	defer c.mu.Unlock()

	if dashboard {
		if c.beacons >= maxConcurrentBeacons {
			return 0, false
		}
	} else {
		if c.inflight {
			return 0, false
		}
		if !c.lastScheduled.IsZero() && now.Sub(c.lastScheduled) < minRefreshInterval {
			return 0, false
		}
	}

	day := now.UTC().Format(time.DateOnly)
	if day != c.budgetDay {
		c.budgetDay = day
		c.budgetUsed = 0
	}
	requestCount := 1
	if c.edgeURL != "" {
		requestCount++
	}
	if c.budgetUsed+requestCount > c.cfg.MaxDailyChecks {
		return 0, false
	}
	c.budgetUsed += requestCount
	c.requestSeq++
	seq := c.requestSeq
	if dashboard {
		c.beacons++
	} else {
		// Only the scheduled cadence is throttled by this, so a busy
		// dashboard never postpones the background timer.
		c.lastScheduled = now
		c.inflight = true
	}
	return seq, true
}

func (c *Checker) release(dashboard bool) {
	c.mu.Lock()
	if dashboard {
		c.beacons--
	} else {
		c.inflight = false
	}
	c.mu.Unlock()
}

func chooseLatest(current, releaseLatest, edgeLatest string) string {
	if !isEdgeVersion(current) {
		return releaseLatest
	}
	if edgeLatest == "" {
		return releaseLatest
	}
	releaseNumbers, releasePre, releaseOk := parseVersion(releaseLatest)
	edgeNumbers, edgePre, edgeOk := parseVersion(edgeLatest)
	if !releaseOk {
		return edgeLatest
	}
	if !edgeOk {
		return releaseLatest
	}
	if cmp := compareReleaseNumbers(releaseNumbers, edgeNumbers); cmp != 0 {
		if cmp > 0 {
			return releaseLatest
		}
		return edgeLatest
	}
	if releasePre != edgePre {
		if releasePre == "" || edgePre == "" {
			if releasePre == "" {
				return releaseLatest
			}
			return edgeLatest
		}
		if prereleaseLess(releasePre, edgePre) {
			return edgeLatest
		}
		return releaseLatest
	}
	currentEdge, _ := parseEdgeCount(current)
	latestEdge, ok := parseEdgeCount(edgeLatest)
	if ok && latestEdge >= currentEdge {
		return edgeLatest
	}
	return releaseLatest
}

func (c *Checker) fetch(ctx context.Context, rawURL string, beacon Beacon) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "text/plain")
	req.Header.Set("User-Agent", fmt.Sprintf("%s/%s", strings.ReplaceAll(c.cfg.App, " ", "-"), c.cfg.Version))
	req.Header.Set("X-GoModel-Version", c.cfg.Version)
	req.Header.Set("X-GoModel-App", c.cfg.App)
	req.Header.Set("X-GoModel-Install", c.installID(ctx))
	if slices.Contains(licenseKinds, c.cfg.License) {
		req.Header.Set("X-GoModel-License", c.cfg.License)
	}
	if accountPattern.MatchString(c.cfg.Account) {
		req.Header.Set("X-GoModel-Account", c.cfg.Account)
	}
	beacon.apply(req)

	resp, err := c.cfg.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("version manifest %s returned %d", c.safeURL, resp.StatusCode)
	}
	// One byte past the cap distinguishes "at the limit" from "longer than
	// the limit", so an oversized body is rejected rather than silently
	// truncated into a plausible-looking version.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxManifestBytes {
		return "", fmt.Errorf("version manifest %s is larger than %d bytes", c.safeURL, maxManifestBytes)
	}
	latest := strings.TrimSpace(string(body))
	if latest == "" || strings.ContainsAny(latest, " \t\n<") {
		return "", fmt.Errorf("version manifest %s did not contain a version", c.safeURL)
	}
	return latest, nil
}

// jitter returns a random duration in [0, d).
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(d))) //nolint:gosec // Scheduling jitter, not a secret.
}
