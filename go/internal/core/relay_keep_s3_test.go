package core

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestRelayKeepS3WireAndRedaction(t *testing.T) {
	req := RelayRequestKeepS3Upload{Uploads: []KeepS3UploadItem{{Path: "a", URL: "https://example/?X-Amz-Signature=SECRET"}}}
	for _, formatted := range []string{fmt.Sprint(req), fmt.Sprintf("%#v", req), fmt.Sprintf("%+v", req.Uploads[0])} {
		if strings.Contains(formatted, "SECRET") {
			t.Fatal(formatted)
		}
	}
	var logs bytes.Buffer
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("request", "payload", req, "item", req.Uploads[0])
	if strings.Contains(logs.String(), "SECRET") {
		t.Fatal(logs.String())
	}
	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := UnmarshalRelayRequestJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	if RelayRequestMinimumProtocol(decoded) != 120 {
		t.Fatal(decoded)
	}
	if _, err = UnmarshalRelayRequestJSON([]byte(`{"method":"keep_s3_upload","params":{}}`)); err == nil {
		t.Fatal("missing uploads accepted")
	}
	response := RelayResponsePayloadKeepS3Scanned{RootID: "1:2", Files: []KeepS3ScannedFile{{Path: "a", Size: 1}}, SkippedSymlinks: 2}
	data, err = json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	decodedResp, err := UnmarshalRelayResponsePayloadJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := decodedResp.(RelayResponsePayloadKeepS3Scanned); !ok || got.RootID != "1:2" {
		t.Fatalf("unexpected decoded scan response: %#v", decodedResp)
	}
	if _, err = UnmarshalRelayResponsePayloadJSON([]byte(`{"type":"keep_s3_scanned","data":{"files":[]}}`)); err == nil {
		t.Fatal("missing count accepted")
	}
}
