package adminaccess

import "testing"

func TestModelServiceTiersRequiresAccountReadGrant(t *testing.T) {
	const path = "/api/v1/admin/accounts/:id/model-service-tiers"
	for _, permission := range []string{"accounts.read", "accounts.identity.read", "accounts.update", ""} {
		policy := Policy{Rules: []Rule{{Permissions: []string{permission}, AllGroups: true, AccountTypes: []string{"oauth"}}}}
		if RouteAllowed(policy, "GET", path) != (permission == "accounts.read") {
			t.Errorf("incorrect grant for %q", permission)
		}
		if RouteAllowed(policy, "POST", path) {
			t.Errorf("read grant allowed mutation for %q", permission)
		}
	}
}
