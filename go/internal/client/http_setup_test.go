package client

import (
	"net/http"
	"testing"
)

func TestSetupSaveReceiptHeaders(t *testing.T) {
	for _, header := range []http.Header{
		nil,
		{SetupReceiptRevisionHeader: {"1"}},
		{SetupReceiptIncarnationHeader: {"daemon"}},
		{SetupReceiptIncarnationHeader: {"daemon"}, SetupReceiptRevisionHeader: {"0"}},
		{SetupReceiptIncarnationHeader: {"daemon"}, SetupReceiptRevisionHeader: {"invalid"}},
		{SetupReceiptIncarnationHeader: {"daemon"}, SetupReceiptRevisionHeader: {"1", "2"}},
	} {
		if receipt := setupReceiptFrom(header); receipt != nil {
			t.Fatalf("got receipt %+v from %v", receipt, header)
		}
	}
}
