package server

import (
	"context"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/gateway"
)

func translatedWorkflowForRequest(
	c *echo.Context,
	resolution *core.RequestModelResolution,
	policyResolver RequestWorkflowPolicyResolver,
) (*core.Workflow, error) {
	if c == nil {
		return nil, nil
	}

	requestID := requestIDFromContextOrHeader(c.Request())
	ctx := c.Request().Context()
	if requestID != "" && strings.TrimSpace(core.GetRequestID(ctx)) != requestID {
		ctx = core.WithRequestID(ctx, requestID)
		c.SetRequest(c.Request().WithContext(ctx))
	}

	return translatedWorkflow(
		c.Request().Context(),
		requestID,
		core.DescribeEndpoint(c.Request().Method, c.Request().URL.Path),
		resolution,
		policyResolver,
	)
}

func translatedWorkflow(
	ctx context.Context,
	requestID string,
	endpoint core.EndpointDescriptor,
	resolution *core.RequestModelResolution,
	policyResolver RequestWorkflowPolicyResolver,
) (*core.Workflow, error) {
	return gateway.TranslatedWorkflow(ctx, strings.TrimSpace(requestID), endpoint, resolution, policyResolver)
}
