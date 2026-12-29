package config

import (
	"reflect"
	"testing"

	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

// TestSSHAuthorizedKeyList: BOOTY_SSHAUTHORIZEDKEYS is split on newlines
// and commas only, so a key's own spaces survive; the flag keeps pflag's
// list (P7).
func TestSSHAuthorizedKeyList(t *testing.T) {
	const (
		one   = "ssh-ed25519 AAAAone lab@ws1"
		two   = "ssh-ed25519 AAAAtwo lab@ws2"
		three = "ssh-rsa BBBBthree lab@node1"
	)
	setup := func(t *testing.T, args ...string) {
		t.Helper()
		viper.Reset()
		t.Cleanup(viper.Reset)
		LoadConfig()
		// The flag as cmd/main.go registers and binds it.
		fs := pflag.NewFlagSet("booty", pflag.ContinueOnError)
		fs.StringSlice(SSHAuthorizedKeys, nil, "")
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		if err := viper.BindPFlags(fs); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		env  string
		args []string
		want []string
	}{
		{"env, one key", one, nil, []string{one}},
		{"env, newlines and commas", one + "\n" + two + ", " + three + "\n", nil, []string{one, two, three}},
		{"repeated flag", "", []string{"--" + SSHAuthorizedKeys + "=" + one, "--" + SSHAuthorizedKeys + "=" + two}, []string{one, two}},
		{"unset", "", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env != "" {
				t.Setenv(EnvName(SSHAuthorizedKeys), tc.env)
			}
			setup(t, tc.args...)
			if got := SSHAuthorizedKeyList(); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("SSHAuthorizedKeyList() = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("set list is trimmed", func(t *testing.T) {
		setup(t)
		viper.Set(SSHAuthorizedKeys, []string{" " + one + " ", "", two})
		if got := SSHAuthorizedKeyList(); !reflect.DeepEqual(got, []string{one, two}) {
			t.Errorf("SSHAuthorizedKeyList() = %q, want %q", got, []string{one, two})
		}
	})
}
