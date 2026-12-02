// Port of the tests in mj-client/src/http.rs.

package client

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestAuthenticatesJSONAndBinaryRequestsAndDecodesAPIFailures(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := NewHttpDaemonClient("http://"+listener.Addr().String(), "endpoint-secret")
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte{0x9b}, 128*1024)
	type exchange struct {
		path, requestBody, contentType, responseStatus, responseBody string
	}
	exchanges := []exchange{
		{"/json", `{"id":42}`, "application/json", "200 OK", `{"id":42}`},
		{"/bytes", string(payload), "application/octet-stream", "200 OK", `{"id":43}`},
		{"/error", "", "", "503 Service Unavailable", `{"error":"restarting","code":"daemon_handoff"}`},
	}
	serverDone := make(chan error, 1)
	go func() {
		serverDone <- func() error {
			for _, exchange := range exchanges {
				stream, err := listener.Accept()
				if err != nil {
					return err
				}
				defer stream.Close()
				reader := textproto.NewReader(bufio.NewReader(stream))
				firstLine, err := reader.ReadLine()
				if err != nil {
					return err
				}
				method := "POST"
				if exchange.path == "/error" {
					method = "GET"
				}
				if want := method + " " + exchange.path + " HTTP/1.1"; firstLine != want {
					return fmt.Errorf("request line %q, want %q", firstLine, want)
				}
				headers, err := reader.ReadMIMEHeader()
				if err != nil {
					return err
				}
				if got := headers.Get("authorization"); got != "Bearer endpoint-secret" {
					return fmt.Errorf("authorization %q", got)
				}
				if got := headers.Get("user-agent"); got != "mj/"+core.PackageVersion {
					return fmt.Errorf("user-agent %q", got)
				}
				if exchange.contentType != "" {
					if got := headers.Get("content-type"); got != exchange.contentType {
						return fmt.Errorf("content-type %q, want %q", got, exchange.contentType)
					}
				}
				if exchange.path == "/bytes" {
					if got := headers.Get("x-upload-name"); got != "fixture" {
						return fmt.Errorf("x-upload-name %q", got)
					}
				}
				length := 0
				if value := headers.Get("content-length"); value != "" {
					if length, err = strconv.Atoi(value); err != nil {
						return err
					}
				}
				body := make([]byte, length)
				if _, err := io.ReadFull(reader.R, body); err != nil {
					return err
				}
				if string(body) != exchange.requestBody {
					return fmt.Errorf("%s: request body of %d bytes differs", exchange.path, len(body))
				}
				response := fmt.Sprintf(
					"HTTP/1.1 %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
					exchange.responseStatus, len(exchange.responseBody), exchange.responseBody)
				if _, err := stream.Write([]byte(response)); err != nil {
					return err
				}
			}
			return nil
		}()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	echoed, err := HttpPostJSON[any](ctx, client, "/json", map[string]any{"id": 42})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(echoed, map[string]any{"id": float64(42)}) {
		t.Fatalf("echoed %#v", echoed)
	}
	headers := http.Header{}
	headers.Set("x-upload-name", "fixture")
	uploaded, err := HttpPostBytes[any](ctx, client, "/bytes", payload, "application/octet-stream", headers)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(uploaded, map[string]any{"id": float64(43)}) {
		t.Fatalf("uploaded %#v", uploaded)
	}
	_, err = HttpGetJSON[any](ctx, client, "/error")
	var failure *HttpApiError
	if !errors.As(err, &failure) {
		t.Fatalf("error %v is not an HTTP API error", err)
	}
	if failure.Status != http.StatusServiceUnavailable {
		t.Fatalf("status %d", failure.Status)
	}
	if failure.Code == nil || *failure.Code != "daemon_handoff" {
		t.Fatalf("code %v", failure.Code)
	}
	if failure.Message != "restarting" {
		t.Fatalf("message %q", failure.Message)
	}
	if !failure.IsHandoff() {
		t.Fatal("a daemon_handoff refusal is not a handoff")
	}
	select {
	case err := <-serverDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("the server did not finish")
	}
}
