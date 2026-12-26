package main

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
	"unas-kitd/internal/web"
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
		signV4(req, id, secret, emptyPayloadHash, when)
		want := "AWS4-HMAC-SHA256 Credential=" + id + "/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=" + signature
		if got := req.Header.Get("Authorization"); got != want {
			t.Errorf("?%s:\n got %s\nwant %s", query, got, want)
		}
	}
}

func TestS3EncodingIsTheOneOfTheSignature(t *testing.T) {
	if got := s3Escape("/bkt/a b+c/é~_-.txt", true); got != "/bkt/a%20b%2Bc/%C3%A9~_-.txt" {
		t.Errorf("path: got %s", got)
	}
	if got := s3Escape("a/b", false); got != "a%2Fb" {
		t.Errorf("query value: got %s", got)
	}
	if got := s3Query(url.Values{"prefix": {"J K/"}, "max-keys": {"2"}, "list-type": {"2"}}); got != "list-type=2&max-keys=2&prefix=J%20K%2F" {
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
		refused, isRefusal := refusalOf(resp).(*web.Refusal)
		if !isRefusal || refused.Status != status {
			t.Errorf("%s: got %+v, want %d", code, refused, status)
		}
	}
	resp := &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("not xml"))}
	if refused := refusalOf(resp).(*web.Refusal); refused.Status != http.StatusBadGateway || !strings.Contains(refused.Msg, "500") {
		t.Errorf("unreadable answer: %+v", refused)
	}
}

func TestAnAnswerThatIsNotXMLIsAFailure(t *testing.T) {
	s3 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "<html>") }))
	defer s3.Close()
	setup := s3Setup{port: strconv.Itoa(s3.Listener.Addr().(*net.TCPAddr).Port), hosts: []string{"127.0.0.1"}, keyIDs: []string{testKeyID}, secret: testSecret,
		cert: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s3.Certificate().Raw})}
	client, err := newS3Client(setup)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.buckets(context.Background()); err == nil || !strings.Contains(err.Error(), "decode the answer") {
		t.Errorf("got %v", err)
	}
	if state, _ := probe(context.Background(), setup); state != "error" {
		t.Errorf("state: got %s", state)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.buckets(canceled); err == nil {
		t.Error("a canceled call succeeded")
	}
}
