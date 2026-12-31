package agent

import (
	"strings"
	"testing"

	"github.com/jeefy/booty/pkg/zfs/plan"
)

func TestRedactJWE(t *testing.T) {
	got := plan.Quote(redactJWE([]string{"zfs", "create", "-o", plan.JWEProperty + "=eyJsecret", "-o", "compression=lz4"}))
	if strings.Contains(got, "eyJsecret") || !strings.Contains(got, "<clevis-jwe>") || !strings.Contains(got, "compression=lz4") {
		t.Fatal(got)
	}
}
