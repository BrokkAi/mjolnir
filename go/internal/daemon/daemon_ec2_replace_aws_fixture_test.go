package daemon

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ec2ReplacementAWSFixture exposes the existing replacement scenarios through
// the AWS query protocol, including service errors and credential resolution.
func ec2ReplacementAWSFixture(t *testing.T, executor core.CommandExecutor) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		action := r.Form.Get("Action")
		var name strings.Builder
		for i, c := range action {
			if i > 0 && unicode.IsUpper(c) {
				name.WriteByte('-')
			}
			name.WriteRune(unicode.ToLower(c))
		}
		args := []string{name.String(), r.Form.Encode()}
		// Existing fakes distinguish an address lookup by its allocation IDs.
		if r.Form.Get("AllocationId.1") != "" {
			args = append(args, "AllocationIds")
		}
		output, err := executor.Execute(&core.CommandSpec{Program: "aws", Args: args})
		if err != nil || output.Status != 0 {
			message := string(output.Stderr)
			if err != nil {
				message = err.Error()
			}
			code := "InternalError"
			if found := regexp.MustCompile(`\(([^)]+)\)`).FindStringSubmatch(message); len(found) > 1 {
				code = found[1]
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprintf(w, "<Response><Errors><Error><Code>%s</Code><Message>denied</Message></Error></Errors><RequestID>test</RequestID></Response>", code)
			return
		}
		var response map[string]any
		if err := json.Unmarshal(output.Stdout, &response); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		_, _ = fmt.Fprintf(w, "<%sResponse>", action)
		if action == "GetCallerIdentity" {
			_, _ = fmt.Fprint(w, "<GetCallerIdentityResult>")
		}
		ec2ReplacementXML(w, response)
		if action == "GetCallerIdentity" {
			_, _ = fmt.Fprint(w, "</GetCallerIdentityResult>")
		}
		_, _ = fmt.Fprintf(w, "</%sResponse>", action)
	}))
	ec2ReplacementAWSEndpoint(t, server)
}

func ec2ReplacementAWSEndpoint(t *testing.T, server *httptest.Server) {
	t.Helper()
	t.Cleanup(server.Close)
	credentials := filepath.Join(t.TempDir(), "credentials")
	if err := os.WriteFile(credentials, []byte("[test-profile]\naws_access_key_id=test\naws_secret_access_key=test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", credentials)
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
	t.Setenv("AWS_ENDPOINT_URL", server.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
}

func ec2ReplacementXML(w http.ResponseWriter, fields map[string]any) {
	names := map[string]string{"PublicIpAddress": "ipAddress", "Reservations": "reservationSet", "Instances": "instancesSet", "State": "instanceState", "Addresses": "addressesSet", "Tags": "tagSet", "SecurityGroups": "securityGroupInfo", "KeyPairs": "keySet", "SpotInstanceRequests": "spotInstanceRequestSet", "Subnets": "subnetSet"}
	for key, value := range fields {
		name := names[key]
		if name == "" {
			name = strings.ToLower(key[:1]) + key[1:]
		}
		_, _ = fmt.Fprintf(w, "<%s>", name)
		switch v := value.(type) {
		case map[string]any:
			ec2ReplacementXML(w, v)
		case []any:
			for _, item := range v {
				_, _ = fmt.Fprint(w, "<item>")
				if obj, ok := item.(map[string]any); ok {
					ec2ReplacementXML(w, obj)
				} else {
					_ = xml.EscapeText(w, []byte(fmt.Sprint(item)))
				}
				_, _ = fmt.Fprint(w, "</item>")
			}
		case nil:
		default:
			_ = xml.EscapeText(w, []byte(fmt.Sprint(v)))
		}
		_, _ = fmt.Fprintf(w, "</%s>", name)
	}
}
