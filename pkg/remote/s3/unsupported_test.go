package s3

import (
	"errors"
	"net/http"
	"slices"
	"testing"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// The production services the real-bucket rows know by name, as the run
// names them in DITTOFS_TEST_S3_SERVICE, for the answers only one of them
// gives.
const (
	serviceDS3      = "cubbit-ds3"
	serviceScaleway = "scaleway-fr-par"
)

// unsupported reports whether err is a service's answer that it does not
// support a call or a value: 501 or 405, or the codes NotImplemented,
// MethodNotAllowed and InvalidStorageClass.
func unsupported(err error) bool {
	if re, ok := errors.AsType[interface {
		error
		HTTPStatusCode() int
	}](err); ok {
		if c := re.HTTPStatusCode(); c == http.StatusNotImplemented || c == http.StatusMethodNotAllowed {
			return true
		}
	}

	apiErr, ok := errors.AsType[smithy.APIError](err)

	return ok && slices.Contains([]string{"NotImplemented", "MethodNotAllowed", "InvalidStorageClass"}, apiErr.ErrorCode())
}

// refused reports whether err is service's refusal of a setting: an answer
// unsupported reads as one, or Cubbit DS3's InvalidRequest on a lifecycle
// configuration.
//
// decision: Cubbit DS3 answers every lifecycle configuration with 400
// InvalidRequest, its refusal of the call; from any other service, or on any
// other call, the code is a malformed request, which fails the row. Withdraw
// it if DS3 is found to answer a lifecycle rule it would hold with
// InvalidRequest.
func refused(service string, err error) bool {
	if unsupported(err) {
		return true
	}

	apiErr, ok := errors.AsType[smithy.APIError](err)
	op, isOp := errors.AsType[*smithy.OperationError](err)

	return service == serviceDS3 && ok && isOp && op.OperationName == "PutBucketLifecycleConfiguration" && apiErr.ErrorCode() == "InvalidRequest"
}

// Only an answer that the service does not support the call or the value
// lets a production row skip; a throttle, a 5xx or a denial does not, and
// DS3's lifecycle InvalidRequest counts from DS3 alone.
func TestRefusedNamesOnlyAnUnsupportedSetting(t *testing.T) {
	status := func(code int) error {
		return &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: code}}, Err: errors.New("answered"),
		}}
	}
	coded := func(code string) error { return &smithy.GenericAPIError{Code: code} }
	on := func(op, code string) error {
		return &smithy.OperationError{ServiceID: "S3", OperationName: op, Err: coded(code)}
	}

	for _, tc := range []struct {
		service string
		err     error
		want    bool
	}{
		{serviceScaleway, status(501), true}, {serviceScaleway, status(405), true},
		{serviceScaleway, coded("NotImplemented"), true}, {serviceScaleway, coded("MethodNotAllowed"), true},
		{serviceScaleway, coded("InvalidStorageClass"), true},
		{serviceDS3, status(503), false}, {serviceDS3, status(500), false}, {serviceDS3, status(403), false},
		{serviceDS3, coded("SlowDown"), false}, {serviceDS3, coded("AccessDenied"), false}, {serviceDS3, coded("InternalError"), false},
		{serviceDS3, errors.New("a dial that failed"), false},
		{serviceDS3, on("PutBucketLifecycleConfiguration", "InvalidRequest"), true},
		{serviceScaleway, on("PutBucketLifecycleConfiguration", "InvalidRequest"), false},
		{serviceDS3, on("PutBucketVersioning", "InvalidRequest"), false}, {serviceDS3, on("PutObject", "InvalidRequest"), false},
		{serviceDS3, coded("InvalidRequest"), false},
	} {
		if got := refused(tc.service, tc.err); got != tc.want {
			t.Errorf("refused(%s, %v) = %v, want %v", tc.service, tc.err, got, tc.want)
		}
	}
}
