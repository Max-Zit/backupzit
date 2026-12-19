package backend

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
)

// The signature of a SAS token never reaches run messages or logs: network
// errors carry the whole request URL. errors.Is still sees the cause.
func TestAzureErrorsHideSAS(t *testing.T) {
	ue := &url.Error{Op: "Get", URL: "https://acct.blob.core.windows.net/c?restype=container&sig=SECRET%2Bx&sv=2022-11-02", Err: context.Canceled}
	err := shortAzureErr(ue)
	if strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), "sig=REDACTED&sv=2022-11-02") {
		t.Errorf("error text %q", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Error("cause lost")
	}
	if plain := errors.New("plain"); shortAzureErr(plain) != plain {
		t.Error("an error without a SAS changed")
	}
}
