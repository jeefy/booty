package config

import (
	"strings"

	"github.com/spf13/viper"
)

// SSHAuthorizedKeyList returns the --sshAuthorizedKeys keys, trimmed, empty
// entries dropped. A key is "type base64 comment", so it must not be split
// on spaces, which viper.GetStringSlice does to an environment value: there
// one key would become three. BOOTY_SSHAUTHORIZEDKEYS (any string value) is
// split on newlines and commas only. A list (the repeated flag, pflag
// already split it on commas) is kept as given.
func SSHAuthorizedKeyList() []string {
	var parts []string
	switch v := viper.Get(SSHAuthorizedKeys).(type) {
	case nil:
		return nil
	case string:
		parts = strings.FieldsFunc(v, func(r rune) bool { return r == '\n' || r == ',' })
	case []string:
		parts = v
	default:
		parts = viper.GetStringSlice(SSHAuthorizedKeys)
	}
	var keys []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			keys = append(keys, p)
		}
	}
	return keys
}
