package imagelab

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
)

// Files generate-key-pair writes into its working directory.
const (
	CosignKey = "cosign.key"
	CosignPub = "cosign.pub"
)

// CosignArgs is the podman argv that runs the pinned COSIGN_IMAGE (whose
// entrypoint is cosign) with args in dir, mounted as the working
// directory /w. COSIGN_PASSWORD is passed from podman's environment, so the
// key's password never appears in an argv. network is "none" for
// generate-key-pair and "host" for sign and verify, which reach ttl.sh,
// Rekor and the Sigstore TUF repository. The image runs as nonroot; --user
// 0:0 maps to the calling user under rootless podman, so a 0700 temp dir is
// writable.
func CosignArgs(dir, image, network string, args ...string) []string {
	out := []string{"run", "--rm", "--network=" + network, "--user", "0:0", "-v", dir + ":/w:Z", "-w", "/w",
		"-e", "COSIGN_PASSWORD", image}
	return append(out, args...)
}

// KeyFingerprint is how Booty names a configured cosign public key in
// image-check reports (redacted in pkg/imagecheck/service.go): "sha256:" and
// the first 8 bytes of the SHA-256 of the trimmed PEM, in hex.
func KeyFingerprint(pub []byte) string {
	h := sha256.Sum256(bytes.TrimSpace(pub))
	return "sha256:" + hex.EncodeToString(h[:8])
}
