package llmclient

import (
	"time"

	"github.com/enterpilot/gomodel/internal/httpclient"
)

type retryBudgets struct {
	gatewayMaxRetries int
	maxAttempts       int
	gatewayRetries    int
	statusRetries     map[int]int
}

func newRetryBudgets(rules []httpclient.AttemptRetryRule, gatewayAttempts int) retryBudgets {
	if gatewayAttempts < 1 {
		gatewayAttempts = 1
	}
	totalRetries := gatewayAttempts - 1
	seen := make(map[int]struct{}, len(rules))
	for _, rule := range rules {
		if rule.MaxRetries <= 0 {
			continue
		}
		if _, ok := seen[rule.Status]; ok {
			continue
		}
		seen[rule.Status] = struct{}{}
		totalRetries += rule.MaxRetries
	}
	return retryBudgets{
		gatewayMaxRetries: gatewayAttempts - 1,
		maxAttempts:       1 + totalRetries,
		statusRetries:     make(map[int]int),
	}
}

func (b *retryBudgets) allowGateway() bool {
	if b.gatewayRetries >= b.gatewayMaxRetries {
		return false
	}
	b.gatewayRetries++
	return true
}

func (b *retryBudgets) allowStatus(rule httpclient.AttemptRetryRule, hasRule bool) (time.Duration, bool) {
	if !hasRule {
		return 0, b.allowGateway()
	}
	if rule.MaxRetries <= 0 || b.statusRetries[rule.Status] >= rule.MaxRetries {
		return 0, false
	}
	b.statusRetries[rule.Status]++
	return rule.Delay, true
}
