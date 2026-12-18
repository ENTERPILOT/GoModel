package ext_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/ext"
)

type stubKeyPolicy struct{}

func (stubKeyPolicy) AuthorizeKey(_ context.Context, _ ext.Authentication, req ext.KeyRequest, _ []ext.KeyInfo) (ext.KeyRequest, error) {
	return req, nil
}

func TestRegistryKeyPolicy(t *testing.T) {
	isUntypedNil := func(p ext.KeyPolicy) bool { return p == nil }

	reg := &ext.Registry{}
	assert.True(t, isUntypedNil(reg.KeyPolicy()))

	p := stubKeyPolicy{}
	reg.RegisterKeyPolicy(p)
	require.Equal(t, p, reg.KeyPolicy())

	reg.RegisterKeyPolicy(nil)
	assert.True(t, isUntypedNil(reg.KeyPolicy()))

	var typedNil *stubKeyPolicy
	reg.RegisterKeyPolicy(typedNil)
	assert.True(t, isUntypedNil(reg.KeyPolicy()))
}
