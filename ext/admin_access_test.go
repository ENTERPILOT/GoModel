package ext

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdminPermissionsAreWellFormedAndUnique(t *testing.T) {
	seen := map[AdminPermission]bool{}
	for _, permission := range AdminPermissions() {
		require.Equal(t, 1, strings.Count(string(permission), ":"), "%s", permission)
		area, action, _ := strings.Cut(string(permission), ":")
		assert.NotEmpty(t, area, "%s", permission)
		assert.NotEmpty(t, action, "%s", permission)
		assert.False(t, seen[permission], "%s is listed twice", permission)
		seen[permission] = true
		assert.True(t, permission.Known())
	}
	assert.False(t, AdminPermission("usage:delete").Known())
}

func TestAdminPermissionsReturnsACopy(t *testing.T) {
	AdminPermissions()[0] = "changed"
	assert.Equal(t, AdminUsageRead, AdminPermissions()[0])
}

func TestAuthenticationContextDoesNotShareAdminGrants(t *testing.T) {
	grants := map[AdminPermission]string{AdminUsageRead: "/team"}
	ctx := WithAuthentication(context.Background(), Authentication{
		PrincipalID: "p", AdminAccess: &AdminAccess{Role: "viewer", Grants: grants},
	})

	// Neither the caller's map nor a reader's copy can widen the stored grants.
	grants[AdminKeysWrite] = "/"
	read, ok := AuthenticationFromContext(ctx)
	require.True(t, ok)
	read.AdminAccess.Grants[AdminUsageRead] = "/"

	again, _ := AuthenticationFromContext(ctx)
	assert.Equal(t, &AdminAccess{Role: "viewer", Grants: map[AdminPermission]string{AdminUsageRead: "/team"}}, again.AdminAccess)

	var none *AdminAccess
	assert.Nil(t, none.Clone())
}
