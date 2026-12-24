package fixture

import "os"

// PosCase: token resolved from env at runtime.
func load() string {
	return os.Getenv("BILLING_TO_NEWAPI_SERVICE_TOKEN")
}
