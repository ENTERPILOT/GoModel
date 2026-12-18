package providers

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// awsRegionExpr is the shape of an AWS region in any public partition:
// "us-east-1", "us-gov-west-1", "cn-north-1", "eusc-de-east-1".
const awsRegionExpr = `[a-z]{2,4}(?:-[a-z]+)+-[0-9]+`

// bedrockServiceExpr names the Bedrock endpoints the adapters talk to: the
// control plane, the runtime and Mantle, each with its FIPS variant.
const bedrockServiceExpr = `bedrock(?:-runtime|-mantle)?(?:-fips)?`

var (
	awsRegionPattern = regexp.MustCompile(`^` + awsRegionExpr + `$`)

	// bedrockHostPattern matches the hosts AWS serves Bedrock on: the regional
	// and dual-stack endpoints of the aws, aws-us-gov, aws-cn and aws-eusc
	// partitions, and the DNS names AWS assigns to an interface VPC endpoint
	// for one of those services. The service and region labels are matched in
	// full, so no other name under an AWS domain (a bucket, a load balancer)
	// qualifies.
	bedrockHostPattern = regexp.MustCompile(`^(?:` +
		bedrockServiceExpr + `\.` + awsRegionExpr + `\.(?:amazonaws\.com(?:\.cn)?|amazonaws\.eu|api\.aws|api\.amazonwebservices\.(?:com\.cn|eu))` +
		`|vpce-[a-z0-9-]+\.` + bedrockServiceExpr + `\.` + awsRegionExpr + `\.vpce\.amazonaws\.com(?:\.cn)?` +
		`)$`)
)

// ErrHostAWSCredentialsWithheld is why a Bedrock adapter refuses a provider
// saved through the admin API that has no API key of its own and a base URL
// outside AWS; see ProviderConfig.Managed.
var ErrHostAWSCredentialsWithheld = errors.New("a base URL that is not an AWS Bedrock endpoint needs an API key saved with the provider: the host's AWS credentials are only sent to AWS Bedrock endpoints")

// IsBedrockDestination reports whether a Bedrock base URL keeps requests on
// AWS's own Bedrock endpoints: none at all, a bare region, or an https URL on
// a Bedrock host and the default port. Adapters use it to decide whether a
// destination may receive a credential taken from the gateway's host
// (AWS_BEARER_TOKEN_BEDROCK or the SDK credential chain) rather than from the
// provider's own configuration (see ProviderConfig.Managed).
func IsBedrockDestination(baseURL string) bool {
	value := strings.TrimSpace(baseURL)
	if value == "" {
		return true
	}
	if !strings.Contains(value, "://") {
		// The SDK builds the hostname from a bare region, so it has to be
		// exactly a region.
		return awsRegionPattern.MatchString(value)
	}
	u, err := url.Parse(value)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	host := strings.TrimSuffix(u.Hostname(), ".")
	// ASCII only: lowercasing folds some non-ASCII letters to ASCII ones
	// ("İ" to "i"), while the HTTP client dials the punycode name, which is
	// a different domain.
	if !isASCII(host) {
		return false
	}
	return bedrockHostPattern.MatchString(strings.ToLower(host))
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// HostAWSCredentialsWithheld reports whether a Bedrock adapter must refuse
// cfg instead of authenticating with the host's AWS credentials. The host's
// credentials belong to whoever runs the gateway. A provider declared in
// config.yaml or the environment comes from that operator; one saved through
// the admin API may come from an identity that is not trusted with host
// secrets, so without a key of its own it reaches AWS's Bedrock endpoints
// only.
func HostAWSCredentialsWithheld(cfg ProviderConfig, ownKeys *Keyring) bool {
	return cfg.Managed && ownKeys.Len() == 0 && !IsBedrockDestination(cfg.BaseURL)
}
