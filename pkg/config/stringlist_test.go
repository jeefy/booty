package config

import (
	"slices"
	"testing"

	"github.com/spf13/viper"
)

func TestStringList(t *testing.T) {
	for _, c := range []struct {
		name    string
		env     string // BOOTY_AUTHADMINS; "" leaves it unset
		set     any    // viper.Set value (a flag or a default); nil leaves it unset
		want    []string
		wantNil bool // nil, not just empty
	}{
		{name: "unset", wantNil: true},
		{name: "env commas", env: "user:a@x,user:b@x", want: []string{"user:a@x", "user:b@x"}},
		{name: "env spaces", env: "ops devs", want: []string{"ops", "devs"}},
		{name: "env commas and spaces", env: " viewers, user:v@x ,,", want: []string{"viewers", "user:v@x"}},
		{name: "env newline", env: "a\nb", want: []string{"a", "b"}},
		{name: "env separators only", env: ","},
		{name: "list kept", set: []string{" a ", "", "b c"}, want: []string{"a", "b c"}},
		{name: "set string", set: "a,b", want: []string{"a", "b"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			LoadConfig()
			if c.env != "" {
				t.Setenv("BOOTY_AUTHADMINS", c.env)
			}
			if c.set != nil {
				viper.Set(AuthAdmins, c.set)
			}
			got := StringList(AuthAdmins)
			if !slices.Equal(got, c.want) {
				t.Errorf("StringList = %q, want %q", got, c.want)
			}
			if c.wantNil && got != nil {
				t.Errorf("StringList = %#v, want nil", got)
			}
		})
	}
}
