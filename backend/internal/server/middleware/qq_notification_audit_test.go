//go:build unit

package middleware

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestQQNotificationCredentialsOmittedFromAudit(t *testing.T) {
	for _, route := range []string{
		"PUT /api/v1/admin/qq-notifications/config",
		"POST /api/v1/admin/qq-notifications/connection-test",
		"POST /api/v1/admin/qq-notifications/groups",
	} {
		_, omitted := auditBodyOmittedRoutes[route]
		require.True(t, omitted, route)
	}
}
