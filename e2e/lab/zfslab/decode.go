// Package zfslab holds the pure helpers of the lab's ZFS phases (3, 4 and
// 5): strict decoding of the fixtures under e2e/lab/testdata/zfs, parsers
// for bootyctl and zfs output, and the small Kubernetes manifests phase 4
// applies. Nothing here touches a machine; the lab-tagged phase files do.
package zfslab

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"gopkg.in/yaml.v3"
)

// DecodeStrict decodes exactly one YAML (or JSON) document into v. It goes
// through JSON, so v's json tags apply, and it rejects fields v lacks.
func DecodeStrict(data []byte, v any) error { return decode(data, v, true) }

// DecodeYAML is DecodeStrict without the unknown-field check, for objects
// the server or the agent filled in (metadata, status).
func DecodeYAML(data []byte, v any) error { return decode(data, v, false) }

// ReadFixture reads path and decodes it with DecodeStrict.
func ReadFixture(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := DecodeStrict(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func decode(data []byte, v any, strict bool) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc any
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return errors.New("empty document")
		}
		return err
	}
	if doc == nil {
		return errors.New("empty document")
	}
	var extra any
	switch err := dec.Decode(&extra); {
	case err == nil:
		return errors.New("more than one document")
	case !errors.Is(err, io.EOF):
		return err
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	jd := json.NewDecoder(bytes.NewReader(raw))
	if strict {
		jd.DisallowUnknownFields()
	}
	return jd.Decode(v)
}
