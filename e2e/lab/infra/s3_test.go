package infra

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestSignV4AWSExample is the "GET Object" example of the Amazon S3 API
// reference, "Signature Calculations for the Authorization Header:
// Transferring Payload in a Single Chunk (AWS Signature Version 4)".
func TestSignV4AWSExample(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-9")
	now := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	if err := signV4(req, emptySHA256, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1", now); err != nil {
		t.Fatal(err)
	}
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, " +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("Authorization =\n%s\nwant\n%s", got, want)
	}
}

func TestSignV4RejectsQuery(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "http://10.77.0.1:19000/velero?location", nil)
	if err != nil {
		t.Fatal(err)
	}
	err = signV4(req, emptySHA256, "a", "b", "us-east-1", time.Now())
	if err == nil || !strings.Contains(err.Error(), "query") {
		t.Errorf("err = %v, want a query-string error", err)
	}
}
