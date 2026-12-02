//go:build integration

package s3fault

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// The pool LocalStack returns holds exactly the certificate a fresh
// handshake is served, a client trusting only it completes a request over
// the HTTPS endpoint, and one trusting an empty pool fails its handshake.
func TestLocalStackHTTPS(t *testing.T) {
	endpoint, transport := LocalStack(t)
	roots := transport().TLSClientConfig.RootCAs
	u, _ := url.Parse(endpoint)
	conn, err := tls.Dial("tcp", dialAddress(u), &tls.Config{ServerName: u.Hostname(), InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("handshake at %s: %v", endpoint, err)
	}
	served := x509.NewCertPool()
	served.AddCert(conn.ConnectionState().PeerCertificates[0])
	_ = conn.Close()
	if !served.Equal(roots) {
		t.Fatal("LocalStack's pool isn't the served certificate alone")
	}
	list := func(roots *x509.CertPool) error {
		tr := transport()
		tr.TLSClientConfig.RootCAs = roots
		defer tr.CloseIdleConnections()
		client := s3.New(s3.Options{
			Region:       emulatorRegion,
			BaseEndpoint: aws.String(endpoint),
			UsePathStyle: true,
			Credentials:  credentials.NewStaticCredentialsProvider(emulatorKeyID, emulatorSecret, ""),
			Retryer:      aws.NopRetryer{},
			HTTPClient:   &http.Client{Timeout: 30 * time.Second, Transport: tr},
		})
		_, err := client.ListBuckets(t.Context(), &s3.ListBucketsInput{})
		return err
	}
	if err := list(roots); err != nil {
		t.Fatalf("ListBuckets at %s trusting only the served certificate: %v", endpoint, err)
	}
	var unknown x509.UnknownAuthorityError
	if err := list(x509.NewCertPool()); !errors.As(err, &unknown) {
		t.Fatalf("ListBuckets at %s trusting an empty pool: %v, want x509.UnknownAuthorityError", endpoint, err)
	}
}
