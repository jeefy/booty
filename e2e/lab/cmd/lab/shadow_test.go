package main

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jeefy/booty/e2e/lab/labenv"
	"github.com/jeefy/booty/e2e/lab/shadow"
)

// shadow fetch reads the production target from the user's environment and,
// when it is missing or malformed, fails with an error naming each variable
// at fault and creates no shadow dir. TestFetchRefusals (package shadow)
// checks that such a target is refused before the prompt and before any
// production command.
func TestShadowFetchNeedsTheProdTarget(t *testing.T) {
	for _, tc := range []struct {
		name, host, data string
		want             []string
	}{
		{"both unset", "", "", []string{"LAB_PROD_HOST", "LAB_PROD_DATA"}},
		{"host unset", "", "/srv/booty-data", []string{"LAB_PROD_HOST"}},
		{"data unset", "prod.example", "", []string{"LAB_PROD_DATA"}},
		{"host is an option", "-oProxyCommand=touch /tmp/x", "/srv/booty-data", []string{"LAB_PROD_HOST"}},
		{"data is relative", "prod.example", "srv/booty-data", []string{"LAB_PROD_DATA"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LAB_PROD_HOST", tc.host)
			t.Setenv("LAB_PROD_DATA", tc.data)
			for _, k := range []string{"LAB_PROD_HOST", "LAB_PROD_DATA"} {
				if os.Getenv(k) == "" {
					if err := os.Unsetenv(k); err != nil {
						t.Fatal(err)
					}
				}
			}
			st := labenv.State{Root: t.TempDir()}
			err := shadowFetch(context.Background(), st, []string{"--from-production"})
			if err == nil {
				t.Fatal("shadow fetch ran without a valid production target")
			}
			for _, v := range tc.want {
				if !strings.Contains(err.Error(), v) {
					t.Errorf("err = %v, want it to name %s", err, v)
				}
			}
			if _, err := os.Stat(shadow.Dir(st)); !os.IsNotExist(err) {
				t.Errorf("created %s: %v", shadow.Dir(st), err)
			}
		})
	}
}

func TestShadowUsageNamesTheTargetVariables(t *testing.T) {
	for _, want := range []string{"LAB_PROD_HOST", "LAB_PROD_DATA"} {
		if !strings.Contains(shadowUsage, want) {
			t.Errorf("shadow usage does not mention %s:\n%s", want, shadowUsage)
		}
	}
}
