package platform

import (
	"strings"
	"testing"
)

func TestMergeBootyEnvKeepsUnknownKeys(t *testing.T) {
	const existing = "# Managed by bootyctl up — edit carefully or reconfigure via bootyctl.\n" +
		"# note\n" +
		"BOOTY_HTTPPORT=9090\n" +
		"BOOTY_OIDCISSUER=https://dex.example\n" +
		"\n" +
		"BOOTY_FLATCARCHANNEL=stable\n" +
		"BOOTY_LABPROBE=keep\n"
	rendered := RenderBootyEnv(BootyServiceConfig{ServerIP: "10.0.0.5", HTTPPort: 8080})
	if got := MergeBootyEnv("", rendered, func(string) bool { return true }); got != rendered {
		t.Errorf("merge into an empty file = %q, want the rendered file %q", got, rendered)
	}

	// The rendered keys existing lacks, appended in rendered's order.
	var appended []string
	for _, line := range strings.Split(strings.TrimSuffix(rendered, "\n"), "\n")[1:] {
		k, _, _ := strings.Cut(line, "=")
		if k != "BOOTY_HTTPPORT" && k != "BOOTY_FLATCARCHANNEL" {
			appended = append(appended, line)
		}
	}
	for _, tc := range []struct {
		name    string
		replace func(string) bool
		port    string
	}{
		{"flag passed", func(k string) bool { return k == "BOOTY_HTTPPORT" }, "BOOTY_HTTPPORT=8080"},
		{"no flag passed", func(string) bool { return false }, "BOOTY_HTTPPORT=9090"},
	} {
		got := MergeBootyEnv(existing, rendered, tc.replace)
		want := BootyEnvHeader + "\n" +
			"# note\n" +
			tc.port + "\n" +
			"BOOTY_OIDCISSUER=https://dex.example\n" +
			"\n" +
			"BOOTY_FLATCARCHANNEL=stable\n" +
			"BOOTY_LABPROBE=keep\n" +
			strings.Join(appended, "\n") + "\n"
		if got != want {
			t.Errorf("%s: merged =\n%s\nwant\n%s", tc.name, got, want)
		}
	}
}

func TestParseBootyEnv(t *testing.T) {
	got := ParseBootyEnv("# c\n\nBOOTY_A=1\n  BOOTY_B = two \nBOOTY_C=\"q v\"\nBOOTY_D='s'\n; c\nnot a pair\nBOOTY_A=last\n")
	want := map[string]string{"BOOTY_A": "last", "BOOTY_B": "two", "BOOTY_C": "q v", "BOOTY_D": "s"}
	if len(got) != len(want) {
		t.Errorf("ParseBootyEnv = %q, want %q", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("ParseBootyEnv[%s] = %q, want %q", k, got[k], v)
		}
	}
}
