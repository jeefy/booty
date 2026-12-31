package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	zfsv1 "github.com/jeefy/booty/pkg/zfs/api/v1alpha1"
	zexec "github.com/jeefy/booty/pkg/zfs/exec"
	"github.com/jeefy/booty/pkg/zfs/plan"
)

// Key material handling. Keys travel only on stdin (zfs load-key/create/
// change-key -o keylocation=prompt, clevis), never on a command line, in
// status or in logs. Provider mapping:
//
//   - tpm2, tang-clevis: a random 32-byte hex key sealed with
//     `clevis encrypt tpm2|tang`; the JWE is kept in the dataset's
//     storage.bluefin.io:clevis-jwe user property and unsealed with
//     `clevis decrypt` on the node.
//   - kubernetes-secret: a hex key (64 hex characters, or 32 raw bytes)
//     from a Secret in the agent's namespace.
//   - passphrase: a passphrase (8-512 bytes) from a Secret in the agent's
//     namespace.
//   - raw-keyfile: a 32-byte key file on the host (keylocation=file://);
//     the agent never reads it.

// sealedKey is a new key and, for clevis providers, its JWE.
type sealedKey struct {
	key []byte
	jwe string
}

func (a *Agent) inputRunner() (zexec.InputRunner, error) {
	r, ok := a.Runner.(zexec.InputRunner)
	if !ok {
		return nil, fmt.Errorf("runner cannot pass key material on stdin")
	}
	return r, nil
}

func clevisProvider(e zfsv1.Encryption) bool {
	return e.KeyProvider == "tpm2" || e.KeyProvider == "tang-clevis"
}

// currentKeys returns the candidate keys that may unlock dataset under e:
// for clevis providers the promoted JWE first, then a pending one left by
// an interrupted rotation.
func (a *Agent) currentKeys(ctx context.Context, dataset string, e zfsv1.Encryption) ([][]byte, error) {
	if !clevisProvider(e) {
		k, err := a.secretKey(ctx, e)
		if err != nil {
			return nil, err
		}
		return [][]byte{k}, nil
	}
	var keys [][]byte
	for _, prop := range []string{plan.JWEProperty, plan.JWEPendingProperty} {
		jwe, err := a.zfsGet(ctx, dataset, prop)
		if err != nil {
			return nil, err
		}
		if jwe == "" || jwe == "-" {
			continue
		}
		key, err := a.unseal(ctx, jwe)
		if err != nil {
			a.logger().Warn("clevis decrypt failed", "dataset", dataset, "property", prop, "error", err)
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("no clevis JWE of %s could be unsealed", dataset)
	}
	return keys, nil
}

// newKey returns new key material for e: a fresh sealed key for clevis
// providers, the referenced Secret's key otherwise.
func (a *Agent) newKey(ctx context.Context, e zfsv1.Encryption) (sealedKey, error) {
	if !clevisProvider(e) {
		k, err := a.secretKey(ctx, e)
		return sealedKey{key: k}, err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return sealedKey{}, err
	}
	key := []byte(hex.EncodeToString(raw))
	jwe, err := a.seal(ctx, key, e)
	if err != nil {
		return sealedKey{}, err
	}
	return sealedKey{key: key, jwe: jwe}, nil
}

func (a *Agent) seal(ctx context.Context, key []byte, e zfsv1.Encryption) (string, error) {
	r, err := a.inputRunner()
	if err != nil {
		return "", err
	}
	argv := []string{"encrypt", "tpm2", "{}"}
	if e.KeyProvider == "tang-clevis" {
		if e.KeyRef == nil || e.KeyRef.TangThumbprint == "" {
			return "", fmt.Errorf("sealing a new tang-clevis key needs keyRef.tangThumbprint (the Tang signing key thumbprint, from tang-show-keys); existing keys still unlock without it")
		}
		// thp pins the server's signing key: clevis refuses an
		// advertisement not signed by it (no trust on first use).
		cfg, _ := json.Marshal(map[string]string{"url": e.KeyRef.TangURL, "thp": e.KeyRef.TangThumbprint})
		argv = []string{"encrypt", "tang", string(cfg)}
	}
	out, err := r.RunInput(ctx, key, "clevis", argv...)
	if err != nil {
		return "", fmt.Errorf("clevis %s: %w", argv[1], err)
	}
	jwe := strings.TrimSpace(string(out))
	if jwe == "" || strings.ContainsAny(jwe, " \t\n") {
		return "", fmt.Errorf("clevis %s returned no compact JWE", argv[1])
	}
	return jwe, nil
}

func (a *Agent) unseal(ctx context.Context, jwe string) ([]byte, error) {
	r, err := a.inputRunner()
	if err != nil {
		return nil, err
	}
	out, err := r.RunInput(ctx, []byte(jwe), "clevis", "decrypt")
	if err != nil {
		return nil, fmt.Errorf("clevis decrypt: %w", err)
	}
	return []byte(strings.TrimSpace(string(out))), nil
}

func (a *Agent) secretNamespace(e zfsv1.Encryption) (string, error) {
	ns := a.Namespace
	if ns == "" {
		ns = DefaultNamespace
	}
	if e.KeyRef.SecretNamespace != "" && e.KeyRef.SecretNamespace != ns {
		return "", fmt.Errorf("key Secrets must live in namespace %s, not %s", ns, e.KeyRef.SecretNamespace)
	}
	return ns, nil
}

// secretKey reads and checks a kubernetes-secret or passphrase key.
func (a *Agent) secretKey(ctx context.Context, e zfsv1.Encryption) ([]byte, error) {
	if e.KeyProvider != "kubernetes-secret" && e.KeyProvider != "passphrase" {
		return nil, fmt.Errorf("provider %s has no key on stdin", e.KeyProvider)
	}
	if a.Kube == nil {
		return nil, fmt.Errorf("no Kubernetes client to read the key Secret")
	}
	ns, err := a.secretNamespace(e)
	if err != nil {
		return nil, err
	}
	data, err := a.Kube.GetSecret(ctx, ns, e.KeyRef.SecretName)
	if err != nil {
		return nil, fmt.Errorf("key Secret %s/%s: %w", ns, e.KeyRef.SecretName, err)
	}
	v, ok := data[e.KeyRef.SecretKey]
	if !ok {
		return nil, fmt.Errorf("key Secret %s/%s has no key %q", ns, e.KeyRef.SecretName, e.KeyRef.SecretKey)
	}
	if e.KeyProvider == "passphrase" {
		v = []byte(strings.TrimRight(string(v), "\r\n"))
		if len(v) < 8 || len(v) > 512 || strings.ContainsAny(string(v), "\n\r") {
			return nil, fmt.Errorf("passphrase in %s/%s must be 8-512 bytes on one line", ns, e.KeyRef.SecretName)
		}
		return v, nil
	}
	if len(v) == 32 {
		return []byte(hex.EncodeToString(v)), nil
	}
	s := strings.TrimSpace(string(v))
	if b, err := hex.DecodeString(s); err != nil || len(b) != 32 {
		return nil, fmt.Errorf("key in %s/%s must be 32 raw bytes or 64 hex characters", ns, e.KeyRef.SecretName)
	}
	return []byte(strings.ToLower(s)), nil
}

// zfsGet returns one property value of a dataset ("" if unset).
func (a *Agent) zfsGet(ctx context.Context, dataset, prop string) (string, error) {
	out, err := a.Runner.Run(ctx, "zfs", "get", "-Hp", "-o", "value", prop, dataset)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// keyedStep runs a step that reads a key on stdin. A new clevis key for
// zfs change-key is staged in the pending JWE property first and promoted
// once change-key succeeded, so a failure at any point leaves a JWE that
// unseals the dataset's actual key.
func (a *Agent) keyedStep(ctx context.Context, s plan.Step, dataset string, preset *sealedKey) ([]byte, error) {
	r, err := a.inputRunner()
	if err != nil {
		return nil, err
	}
	run := func(key []byte) ([]byte, error) {
		return r.RunInput(ctx, append(append([]byte(nil), key...), '\n'), s.Argv[0], s.Argv[1:]...)
	}
	var key []byte
	rotate := false
	switch {
	case preset != nil:
		key = preset.key
	case s.Key.Purpose == plan.KeyCurrent:
		keys, err := a.currentKeys(ctx, dataset, s.Key.Encryption)
		if err != nil {
			return nil, err
		}
		var out []byte
		for _, k := range keys {
			if out, err = run(k); err == nil {
				return out, nil
			}
		}
		return out, err
	default:
		nk, err := a.newKey(ctx, s.Key.Encryption)
		if err != nil {
			return nil, err
		}
		key = nk.key
		if nk.jwe != "" {
			rotate = true
			preset = &nk
			if _, err := a.Runner.Run(ctx, "zfs", "set", plan.JWEPendingProperty+"="+nk.jwe, dataset); err != nil {
				return nil, fmt.Errorf("staging the new sealed key: %w", err)
			}
		}
	}
	out, err := run(key)
	if err != nil {
		return out, err
	}
	if rotate {
		if _, err := a.Runner.Run(ctx, "zfs", "set", plan.JWEProperty+"="+preset.jwe, dataset); err != nil {
			return out, fmt.Errorf("key changed but promoting the sealed key failed (it stays in %s): %w", plan.JWEPendingProperty, err)
		}
		if _, err := a.Runner.Run(ctx, "zfs", "inherit", plan.JWEPendingProperty, dataset); err != nil {
			a.logger().Warn("clearing pending JWE", "dataset", dataset, "error", err)
		}
	}
	return out, nil
}
