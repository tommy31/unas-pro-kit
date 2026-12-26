package s3_test

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/aws/smithy-go"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/s3"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// TestAnswersOfTheS3ServerBecomeRefusals checks what the page shows for each error of the S3 server.
func TestAnswersOfTheS3ServerBecomeRefusals(t *testing.T) {
	cases := map[string]int{
		"NoSuchBucket": http.StatusNotFound, "NoSuchKey": http.StatusNotFound, "BucketAlreadyExists": http.StatusConflict,
		"BucketNotEmpty": http.StatusConflict, "InvalidBucketName": http.StatusBadRequest, "AccessDenied": http.StatusBadGateway,
	}
	for code, status := range cases {
		refused, isRefusal := s3.RefusalOf(&smithy.GenericAPIError{Code: code}).(*web.Refusal)
		if !isRefusal || refused.Status != status {
			t.Errorf("%s: got %+v, want %d", code, refused, status)
		}
	}
	stopped, isRefusal := s3.RefusalOf(fmt.Errorf("dial: %w", syscall.ECONNREFUSED)).(*web.Refusal)
	if !isRefusal || stopped.Code != "ErrS3Stopped" {
		t.Errorf("a server that does not listen: got %+v", stopped)
	}
	var refused *web.Refusal
	if err := s3.RefusalOf(errors.New("no route")); errors.As(err, &refused) || !strings.Contains(err.Error(), "call the S3 server") {
		t.Errorf("a failure that is not an answer: got %v, want a failure of the service", err)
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
	if _, err := client.Buckets(context.Background()); err == nil || !strings.Contains(err.Error(), "call the S3 server") {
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
