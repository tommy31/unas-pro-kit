package s3_test

import (
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/s3"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

func TestSignV4MatchesTheExamplesOfTheAWSDocumentation(t *testing.T) {
	// The example key pair and signatures of "Signature Calculations for the Authorization Header" in the Amazon S3 API reference.
	const id, secret = "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	when := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	cases := map[string]string{
		"lifecycle=":          "fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543",
		"max-keys=2&prefix=J": "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7",
	}
	for query, signature := range cases {
		req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/?"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		s3.SignV4(req, id, secret, s3.EmptyPayloadHash, when)
		want := "AWS4-HMAC-SHA256 Credential=" + id + "/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=" + signature
		if got := req.Header.Get("Authorization"); got != want {
			t.Errorf("?%s:\n got %s\nwant %s", query, got, want)
		}
	}
}

func TestS3EncodingIsTheOneOfTheSignature(t *testing.T) {
	if got := s3.Escape("/bkt/a b+c/é~_-.txt", true); got != "/bkt/a%20b%2Bc/%C3%A9~_-.txt" {
		t.Errorf("path: got %s", got)
	}
	if got := s3.Escape("a/b", false); got != "a%2Fb" {
		t.Errorf("query value: got %s", got)
	}
	if got := s3.Query(url.Values{"prefix": {"J K/"}, "max-keys": {"2"}, "list-type": {"2"}}); got != "list-type=2&max-keys=2&prefix=J%20K%2F" {
		t.Errorf("query: got %s", got)
	}
}

func TestAnswersOfTheS3ServerBecomeRefusals(t *testing.T) {
	cases := map[string]int{
		"NoSuchBucket": http.StatusNotFound, "NoSuchKey": http.StatusNotFound, "BucketAlreadyExists": http.StatusConflict,
		"BucketNotEmpty": http.StatusConflict, "InvalidBucketName": http.StatusBadRequest, "AccessDenied": http.StatusBadGateway,
	}
	for code, status := range cases {
		resp := &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader("<Error><Code>" + code + "</Code></Error>"))}
		refused, isRefusal := s3.RefusalOf(resp).(*web.Refusal)
		if !isRefusal || refused.Status != status {
			t.Errorf("%s: got %+v, want %d", code, refused, status)
		}
	}
	resp := &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("not xml"))}
	if refused := s3.RefusalOf(resp).(*web.Refusal); refused.Status != http.StatusBadGateway || !strings.Contains(refused.Msg, "500") {
		t.Errorf("unreadable answer: %+v", refused)
	}
}

func TestAnAnswerThatIsNotXMLIsAFailure(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "<html>") }))
	defer server.Close()
	setup := s3.Setup{Port: strconv.Itoa(server.Listener.Addr().(*net.TCPAddr).Port), Hosts: []string{"127.0.0.1"}, KeyIDs: []string{testKeyID}, Secret: testSecret,
		Cert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})}
	client, err := s3.NewClient(setup)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Buckets(context.Background()); err == nil || !strings.Contains(err.Error(), "decode the answer") {
		t.Errorf("got %v", err)
	}
	if state, _ := s3.Probe(context.Background(), setup); state != "error" {
		t.Errorf("state: got %s", state)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Buckets(canceled); err == nil {
		t.Error("a canceled call succeeded")
	}
}
