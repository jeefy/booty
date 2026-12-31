package config

// SSHAuthorizedKeyList returns the --sshAuthorizedKeys keys, trimmed, empty
// entries dropped. A key is "type base64 comment", so it must not be split
// on spaces, which viper.GetStringSlice does to an environment value: there
// one key would become three. BOOTY_SSHAUTHORIZEDKEYS (any string value) is
// split on newlines and commas only. A list (the repeated flag, pflag
// already split it on commas) is kept as given.
func SSHAuthorizedKeyList() []string {
	return splitList(SSHAuthorizedKeys, func(r rune) bool { return r == '\n' || r == ',' })
}
