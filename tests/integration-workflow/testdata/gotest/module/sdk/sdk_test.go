package sdk

import (
	"os"
	"testing"
	"time"
)

// setup skips without an endpoint and admin token, as the real integration tests do; FIXTURE_MODE picks what the
// tests do otherwise.
func setup(t *testing.T) string {
	t.Helper()
	if os.Getenv("ZROK2_API_ENDPOINT") == "" || os.Getenv("ZROK2_ADMIN_TOKEN") == "" {
		t.Skip("ZROK2_ADMIN_TOKEN not set — skipping integration tests")
	}
	return os.Getenv("FIXTURE_MODE")
}

func TestIntegrationEnableDisable(t *testing.T) {
	switch setup(t) {
	case "panic":
		panic("enable environment: unexpected nil")
	case "timeout":
		time.Sleep(time.Minute)
	}
}

func TestIntegrationShareLifecycle(t *testing.T) {
	if setup(t) == "fail" {
		t.Errorf("create share with admin token '%s': 401 unauthorized", os.Getenv("ZROK2_ADMIN_TOKEN"))
	}
}

func TestIntegrationAccessLifecycle(t *testing.T) {
	setup(t)
}

func TestIntegrationOverview(t *testing.T) {
	if setup(t) == "skip-one" {
		t.Skip("controller has no overview")
	}
}
