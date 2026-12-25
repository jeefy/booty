// Package imagelab holds the helpers of the lab's phase 8 (image checks):
// the throwaway images it pushes to ttl.sh, the cosign podman argv, and
// strict parsers for `bootyctl fleet image-check --json`, `bootyctl fleet
// fleets` output and Booty's audit log.
package imagelab

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"

	"github.com/jeefy/booty/pkg/imagecheck"
)

const (
	// Registry is the anonymous public registry phase 8 pushes to. Booty's
	// scan pods cannot pull from the lab's private registry with its
	// self-signed CA (F6).
	Registry = "ttl.sh"
	// Tag makes ttl.sh delete the image two hours after the push.
	Tag = "2h"

	// KindSigned, KindUnsigned and KindVuln are the three images of a run.
	// KindMissing names an image of the run that is never pushed, so its
	// check fails (F12).
	KindSigned   = "signed"
	KindUnsigned = "unsigned"
	KindVuln     = "vuln"
	KindMissing  = "missing"

	// VulnSource is an old base image with known CRITICAL findings:
	// Alpine 3.12.0, created 2020-05-29. VulnSourceDigest is its
	// linux/amd64 manifest (Docker schema 2, one layer); it is copied to
	// ttl.sh unchanged, so the copy keeps the digest.
	VulnSource                     = "registry-1.docker.io/library/alpine"
	VulnSourceDigest digest.Digest = "sha256:a15790640a6690aa1730c38cf0a440e2aa44aaca9b0e8931a9f2b0d7cc90fd65"

	// MarkerFile is the only file in the layer of the images BuildImage
	// makes.
	MarkerFile = "booty-lab-marker"
)

// VulnCVEs are CRITICAL findings in VulnSource. The Alpine v3.12 secdb
// fixes them in versions newer than the image's apk-tools 2.10.5-r1
// (CVE-2021-36159, fixed in 2.10.7-r0), openssl 1.1.1g-r0 (CVE-2021-3711,
// fixed in 1.1.1l-r0) and zlib 1.2.11-r3 (CVE-2022-37434, fixed in
// 1.2.12-r2).
var VulnCVEs = []string{"CVE-2021-36159", "CVE-2021-3711", "CVE-2022-37434"}

// RandomID returns 16 hex characters from crypto/rand. Phase 8 uses one as
// the <run> part of its image names, because anyone can push to ttl.sh,
// and one as the throwaway key's password.
func RandomID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Refs are a run's three images, as tags, and the image it never pushes.
type Refs struct {
	Signed, Unsigned, Vuln, Missing string
}

// NewRefs names run id's images ttl.sh/booty-lab-<id>-<kind>:2h.
func NewRefs(id string) Refs {
	ref := func(kind string) string { return Registry + "/booty-lab-" + id + "-" + kind + ":" + Tag }
	return Refs{Signed: ref(KindSigned), Unsigned: ref(KindUnsigned), Vuln: ref(KindVuln), Missing: ref(KindMissing)}
}

// Pinned is ref's repository at digest d. Booty writes this form into the
// fleet once a check resolved the tag (imagecheck.Pin).
func Pinned(ref string, d digest.Digest) string {
	return imagecheck.Repository(ref) + "@" + d.String()
}

// Image is a one-layer image held in memory and tagged Ref in Store.
type Image struct {
	Store    *memory.Store
	Ref      string
	Manifest ocispec.Descriptor
}

// BuildImage builds the kind image of run id: an OCI image for linux/amd64
// whose only layer holds MarkerFile with "booty-lab <kind> <id>\n". The
// marker gives each kind and run its own digest, so the signature on the
// signed image never covers the unsigned one. The build is deterministic.
func BuildImage(ctx context.Context, kind, id string) (Image, error) {
	marker := []byte("booty-lab " + kind + " " + id + "\n")
	var layer bytes.Buffer
	tw := tar.NewWriter(&layer)
	hdr := &tar.Header{Typeflag: tar.TypeReg, Name: MarkerFile, Mode: 0o644, Size: int64(len(marker)),
		ModTime: time.Unix(0, 0), Format: tar.FormatUSTAR}
	if err := tw.WriteHeader(hdr); err != nil {
		return Image{}, err
	}
	if _, err := tw.Write(marker); err != nil {
		return Image{}, err
	}
	if err := tw.Close(); err != nil {
		return Image{}, err
	}
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write(layer.Bytes()); err != nil {
		return Image{}, err
	}
	if err := zw.Close(); err != nil {
		return Image{}, err
	}
	cfg, err := json.Marshal(ocispec.Image{
		Platform: ocispec.Platform{Architecture: "amd64", OS: "linux"},
		RootFS:   ocispec.RootFS{Type: "layers", DiffIDs: []digest.Digest{digest.FromBytes(layer.Bytes())}},
	})
	if err != nil {
		return Image{}, err
	}
	layerDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageLayerGzip, gz.Bytes())
	cfgDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageConfig, cfg)
	man, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    cfgDesc,
		Layers:    []ocispec.Descriptor{layerDesc},
	})
	if err != nil {
		return Image{}, err
	}
	manDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, man)
	store := memory.New()
	for _, b := range []struct {
		desc ocispec.Descriptor
		data []byte
	}{{layerDesc, gz.Bytes()}, {cfgDesc, cfg}, {manDesc, man}} {
		if err := store.Push(ctx, b.desc, bytes.NewReader(b.data)); err != nil {
			return Image{}, err
		}
	}
	if err := store.Tag(ctx, manDesc, kind); err != nil {
		return Image{}, err
	}
	return Image{Store: store, Ref: kind, Manifest: manDesc}, nil
}

// NewRepository is ref's repository (tag or digest dropped), reached
// anonymously through client.
func NewRepository(ref string, client *http.Client) (*remote.Repository, error) {
	repo, err := remote.NewRepository(imagecheck.Repository(ref))
	if err != nil {
		return nil, err
	}
	repo.Client = &auth.Client{Client: client, Cache: auth.NewCache()}
	return repo, nil
}

// Copy copies srcRef (a tag or digest) from src to dst, tags it tag, and
// checks that the copied manifest is want.
func Copy(ctx context.Context, src oras.ReadOnlyTarget, srcRef string, dst oras.Target, tag string, want digest.Digest) error {
	desc, err := oras.Copy(ctx, src, srcRef, dst, tag, oras.DefaultCopyOptions)
	if err != nil {
		return err
	}
	if desc.Digest != want {
		return fmt.Errorf("copied %s as %s, want %s", srcRef, desc.Digest, want)
	}
	return nil
}

// Retry runs f up to attempts times and returns nil on the first success.
// It waits first, then twice as long after each further failure, and
// returns the last error once the attempts or ctx run out.
func Retry(ctx context.Context, attempts int, first time.Duration, f func(context.Context) error) error {
	wait := first
	var err error
	for i := range attempts {
		if i > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("%w after %d attempts: %w", ctx.Err(), i, err)
			case <-time.After(wait):
			}
			wait *= 2
		}
		if err = f(ctx); err == nil {
			return nil
		}
	}
	return fmt.Errorf("%d attempts: %w", attempts, err)
}
