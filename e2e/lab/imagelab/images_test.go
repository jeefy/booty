package imagelab

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
	"oras.land/oras-go/v2/registry/remote/auth"
)

// testID is the run id of the fixtures in testdata.
const testID = "0123456789abcdef"

// The manifests BuildImage makes for testID; the image-check fixtures pin
// these digests.
const (
	signedDigest   digest.Digest = "sha256:0300d9675433e4acdb04143184f75bc0a51dc8768b98fed5ccfd7fe2235f11f3"
	unsignedDigest digest.Digest = "sha256:e48de42cbcc94319d8c57a2e4f13ceafafc3204218495944669ef1d1d08af361"
)

func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// jsonEqual fails unless a and b hold the same JSON value.
func jsonEqual(t *testing.T, a, b []byte) {
	t.Helper()
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(va, vb) {
		t.Errorf("JSON differs:\n%s\nwant\n%s", a, b)
	}
}

func TestNewRefs(t *testing.T) {
	got := NewRefs(testID)
	want := Refs{
		Signed:   "ttl.sh/booty-lab-0123456789abcdef-signed:2h",
		Unsigned: "ttl.sh/booty-lab-0123456789abcdef-unsigned:2h",
		Vuln:     "ttl.sh/booty-lab-0123456789abcdef-vuln:2h",
		Missing:  "ttl.sh/booty-lab-0123456789abcdef-missing:2h",
	}
	if got != want {
		t.Errorf("NewRefs = %+v, want %+v", got, want)
	}
	if p := Pinned(got.Vuln, VulnSourceDigest); p != "ttl.sh/booty-lab-0123456789abcdef-vuln@"+VulnSourceDigest.String() {
		t.Errorf("Pinned = %q", p)
	}
}

func TestRandomID(t *testing.T) {
	a, err := RandomID()
	if err != nil {
		t.Fatal(err)
	}
	b, err := RandomID()
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(a) || a == b {
		t.Errorf("RandomID = %q then %q, want two different 16-character hex strings", a, b)
	}
}

func fetch(t *testing.T, s *memory.Store, d ocispec.Descriptor) []byte {
	t.Helper()
	b, err := content.FetchAll(context.Background(), s, d)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func strictJSON(t *testing.T, b []byte, v any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("decode %s: %v", b, err)
	}
}

func TestBuildImage(t *testing.T) {
	ctx := context.Background()
	for kind, want := range map[string]digest.Digest{KindSigned: signedDigest, KindUnsigned: unsignedDigest} {
		img, err := BuildImage(ctx, kind, testID)
		if err != nil {
			t.Fatal(err)
		}
		if img.Manifest.Digest != want || img.Ref != kind {
			t.Errorf("%s: manifest %s ref %q, want %s %q", kind, img.Manifest.Digest, img.Ref, want, kind)
		}
		if d, err := img.Store.Resolve(ctx, kind); err != nil || d.Digest != want {
			t.Errorf("%s: store resolves %q to %v (%v)", kind, kind, d.Digest, err)
		}
		var m ocispec.Manifest
		strictJSON(t, fetch(t, img.Store, img.Manifest), &m)
		if m.MediaType != ocispec.MediaTypeImageManifest || m.Config.MediaType != ocispec.MediaTypeImageConfig ||
			len(m.Layers) != 1 || m.Layers[0].MediaType != ocispec.MediaTypeImageLayerGzip {
			t.Fatalf("%s: manifest %+v", kind, m)
		}
		var cfg ocispec.Image
		strictJSON(t, fetch(t, img.Store, m.Config), &cfg)
		zr, err := gzip.NewReader(bytes.NewReader(fetch(t, img.Store, m.Layers[0])))
		if err != nil {
			t.Fatal(err)
		}
		layer, err := io.ReadAll(zr)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.OS != "linux" || cfg.Architecture != "amd64" || cfg.RootFS.Type != "layers" ||
			!reflect.DeepEqual(cfg.RootFS.DiffIDs, []digest.Digest{digest.FromBytes(layer)}) {
			t.Errorf("%s: config %+v", kind, cfg)
		}
		tr := tar.NewReader(bytes.NewReader(layer))
		hdr, err := tr.Next()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Name != MarkerFile || string(data) != "booty-lab "+kind+" "+testID+"\n" {
			t.Errorf("%s: layer has %q = %q", kind, hdr.Name, data)
		}
		if _, err := tr.Next(); !errors.Is(err, io.EOF) {
			t.Errorf("%s: layer has more than one entry (%v)", kind, err)
		}
	}
	other, err := BuildImage(ctx, KindSigned, "fedcba9876543210")
	if err != nil {
		t.Fatal(err)
	}
	if other.Manifest.Digest == signedDigest {
		t.Error("another run's signed image has the same digest")
	}
}

func TestCopy(t *testing.T) {
	ctx := context.Background()
	img, err := BuildImage(ctx, KindSigned, testID)
	if err != nil {
		t.Fatal(err)
	}
	dst := memory.New()
	if err := Copy(ctx, img.Store, img.Ref, dst, Tag, signedDigest); err != nil {
		t.Fatal(err)
	}
	if d, err := dst.Resolve(ctx, Tag); err != nil || d.Digest != signedDigest {
		t.Errorf("copy resolves %q to %v (%v)", Tag, d.Digest, err)
	}
	var m ocispec.Manifest
	strictJSON(t, fetch(t, dst, img.Manifest), &m)
	for _, d := range append([]ocispec.Descriptor{m.Config}, m.Layers...) {
		if ok, err := dst.Exists(ctx, d); err != nil || !ok {
			t.Errorf("copy lacks %s (%v)", d.Digest, err)
		}
	}
	err = Copy(ctx, img.Store, img.Ref, memory.New(), Tag, unsignedDigest)
	if err == nil || !strings.Contains(err.Error(), "want "+unsignedDigest.String()) {
		t.Errorf("Copy with the wrong digest: %v", err)
	}
}

func TestNewRepository(t *testing.T) {
	client := &http.Client{}
	for ref, want := range map[string][2]string{
		"ttl.sh/booty-lab-0123456789abcdef-signed:2h": {"ttl.sh", "booty-lab-0123456789abcdef-signed"},
		VulnSource: {"registry-1.docker.io", "library/alpine"},
	} {
		repo, err := NewRepository(ref, client)
		if err != nil {
			t.Fatal(err)
		}
		r := repo.Reference
		if r.Registry != want[0] || r.Repository != want[1] || r.Reference != "" || repo.PlainHTTP {
			t.Errorf("NewRepository(%q) = %+v plainHTTP %v", ref, r, repo.PlainHTTP)
		}
		if c, ok := repo.Client.(*auth.Client); !ok || c.Client != client || c.Credential != nil {
			t.Errorf("NewRepository(%q) client %#v, want an anonymous auth.Client on the given client", ref, repo.Client)
		}
	}
}

func TestRetry(t *testing.T) {
	ctx := context.Background()
	n := 0
	err := Retry(ctx, 4, time.Millisecond, func(context.Context) error {
		if n++; n < 3 {
			return errors.New("boom")
		}
		return nil
	})
	if err != nil || n != 3 {
		t.Errorf("Retry = %v after %d calls, want nil after 3", err, n)
	}
	err = Retry(ctx, 3, time.Millisecond, func(context.Context) error { return errors.New("boom") })
	if err == nil || err.Error() != "3 attempts: boom" {
		t.Errorf("Retry = %v, want 3 attempts: boom", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	err = Retry(cctx, 3, time.Hour, func(context.Context) error { return errors.New("boom") })
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "boom") {
		t.Errorf("Retry on a cancelled context = %v", err)
	}
}
