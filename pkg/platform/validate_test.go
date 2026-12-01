package platform

import "testing"

func TestValidateRepo(t *testing.T) {
	for _, ok := range []string{"homelab/homelab", "me/my-repo.x", "A_b/c"} {
		if err := ValidateRepo(ok); err != nil {
			t.Errorf("ValidateRepo(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "nope", "/x", "x/", "a/b/c", "a/b\nmetadata: x", "a/b c", "a/b.git", "a/../b", "-a/b"} {
		if err := ValidateRepo(bad); err == nil {
			t.Errorf("ValidateRepo(%q) = nil, want error", bad)
		}
	}
}

func TestValidateImageRef(t *testing.T) {
	for _, ok := range []string{DefaultBootyContainerImage, "ghcr.io/jeefy/booty:v1.2.3", "localhost:5000/booty", "booty@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"} {
		if err := ValidateImageRef(ok); err != nil {
			t.Errorf("ValidateImageRef(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"", "x\n      command: [sh]", "a b", "img:\"x\"", "UPPER/case"} {
		if err := ValidateImageRef(bad); err == nil {
			t.Errorf("ValidateImageRef(%q) = nil, want error", bad)
		}
	}
}

func TestRenderGitOpsRepoRejectsInjection(t *testing.T) {
	if _, err := RenderGitOpsRepo(TemplateOptions{Repo: "a/b\n  evil: true"}); err == nil {
		t.Fatal("expected error for injected repo")
	}
	if _, err := RenderGitOpsRepo(TemplateOptions{BootyImage: "x\n  evil: true"}); err == nil {
		t.Fatal("expected error for injected image")
	}
	if _, err := RenderGitOpsRepo(TemplateOptions{BootyURL: "http://x\n  evil: true"}); err == nil {
		t.Fatal("expected error for injected booty URL")
	}
}
