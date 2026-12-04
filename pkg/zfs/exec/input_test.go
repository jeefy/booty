package exec

import (
	"context"
	"testing"
)

func TestRunInput(t *testing.T) {
	out, err := HostRunner{}.RunInput(context.Background(), []byte("secret"), "cat")
	if err != nil || string(out) != "secret" {
		t.Fatalf("%q %v", out, err)
	}
	f := NewFakeRunner()
	f.Set("zfs load-key -L prompt t/x", nil, nil)
	if _, err := f.RunInput(context.Background(), []byte("k"), "zfs", "load-key", "-L", "prompt", "t/x"); err != nil || string(f.Inputs[0]) != "k" || len(f.CallsSnapshot()) != 1 {
		t.Fatalf("%v %v", err, f.Inputs)
	}
}
