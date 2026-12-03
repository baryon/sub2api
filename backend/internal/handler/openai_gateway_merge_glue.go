package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func applyFailoverResponseHeaders(c *gin.Context, failoverErr *service.UpstreamFailoverError, cfg *config.Config) {
	if c == nil || failoverErr == nil {
		return
	}
	applyRateLimitRetryAfter(c, failoverErr, cfg)
	if failoverErr.Platform == service.PlatformDeepSeek && failoverErr.StatusCode == http.StatusPaymentRequired {
		// Preserve DeepSeek's billing cooldown alongside its 402 response.
		if seconds, ok := service.UpstreamRateLimitRetryAfterSeconds(http.StatusTooManyRequests, failoverErr.ResponseHeaders, nil, service.DownstreamRetryAfterMaxSeconds(cfg)); ok {
			c.Header("Retry-After", strconv.Itoa(seconds))
		}
	}
	copyFailoverRequestIDs(c, failoverErr.ResponseHeaders)
}

func copyFailoverRequestIDs(c *gin.Context, headers http.Header) {
	if c == nil || headers == nil {
		return
	}
	for _, key := range []string{"x-request-id", "x-deepseek-request-id"} {
		value := strings.TrimSpace(headers.Get(key))
		if value != "" && len(value) <= 256 && !strings.ContainsAny(value, "\r\n") {
			c.Header(key, value)
		}
	}
}

func validateResponsesWebSocketTurnPlatform(
	c *gin.Context,
	apiKey *service.APIKey,
	ctx context.Context,
	connectionPlatform string,
	model string,
) error {
	if apiKey == nil || apiKey.Group == nil || apiKey.Group.Platform != service.PlatformComposite {
		return nil
	}
	_, targetPlatform, err := resolveResponsesWebSocketTarget(c, apiKey, ctx, model)
	if err != nil {
		return responsesWebSocketTurnRouteError(model, err)
	}
	if targetPlatform == connectionPlatform {
		return nil
	}
	cause := fmt.Errorf(
		"%w: connection platform %q cannot serve target platform %q for model %q",
		errOpenAIWSUnsupportedModelSwitch,
		strings.TrimSpace(connectionPlatform),
		strings.TrimSpace(targetPlatform),
		strings.TrimSpace(model),
	)
	return service.NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "model switch requires reconnect", cause)
}

// responsesWebSocketTurnRouteError maps a failed route resolution of a later turn: a model with no matching route
// would need another connection (the same close as a switch to a model of another platform), a failing route lookup
// is a server-side error.
func responsesWebSocketTurnRouteError(model string, err error) error {
	if errors.Is(err, errResponsesWebSocketCompositeTargetUnresolved) {
		cause := fmt.Errorf("%w: model %q has no route in this Composite group", errOpenAIWSUnsupportedModelSwitch, strings.TrimSpace(model))
		return service.NewOpenAIWSClientCloseError(coderws.StatusPolicyViolation, "model switch requires reconnect", cause)
	}
	return service.NewOpenAIWSClientCloseError(coderws.StatusInternalError, "Failed to resolve composite model route", err)
}

func shouldRecordDeepSeekPartialUsage(account *service.Account, result *service.OpenAIForwardResult, forwardErr error) bool {
	if account == nil || !account.IsDeepSeekAPIKey() || result == nil || forwardErr == nil ||
		result.ImageCount > 0 || result.UpstreamTerminalEvent == "response.failed" || !result.HasBillableTokenUsage() {
		return false
	}
	var failoverErr *service.UpstreamFailoverError
	return !errors.As(forwardErr, &failoverErr)
}
