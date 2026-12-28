package fixture

import "os"

// NegCase: hardcoded cross-repo service token literal in production code.
var WischoicerBillingInternalServiceToken = "newapi-static-token-0123456789"

func init() {
	os.Setenv("BILLING_TO_NEWAPI_SERVICE_TOKEN", "hardcoded-env-token-123456")
}
