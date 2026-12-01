package grpcsrv

import (
	"errors"
	"net/http"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Prescott-Data/nexus-framework/nexus-gateway/pkg/usecase"
)

// A consent the broker refuses reaches a gRPC caller as a status it can act on.
func TestConsentErrorStatuses(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want codes.Code
	}{
		{usecase.ErrInvalidAccountID, codes.InvalidArgument},
		{&usecase.BrokerStatusError{Status: http.StatusBadRequest, Body: []byte(`{"error":"invalid_prompt"}`)}, codes.InvalidArgument},
		{&usecase.BrokerStatusError{Status: http.StatusNotFound, Body: []byte(`{"error":"account_not_found"}`)}, codes.NotFound},
	} {
		if got := status.Code(consentError(tc.err)); got != tc.want {
			t.Errorf("%v: got %v, want %v", tc.err, got, tc.want)
		}
	}
	other := errors.New("broker down")
	if got := consentError(other); got != other {
		t.Errorf("other errors pass through unchanged, got %v", got)
	}
}
