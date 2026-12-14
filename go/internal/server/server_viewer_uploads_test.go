// Port of the attachment and prompt tests of mj-server/src/server/tests.rs.
// Each runs in a data directory of its own (inIsolatedStore): image routes
// store attachments under it.

package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const validImageBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

func sampleImage(pixels int) ViewerPromptImage {
	return ViewerPromptImage{
		DataBase64: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, pixels)),
		MimeType:   "image/png",
		Width:      32,
		Height:     24,
	}
}

func sampleValidImage() ViewerPromptImage {
	return ViewerPromptImage{DataBase64: validImageBase64, MimeType: "image/png", Width: 1, Height: 1}
}

func imageCapable(snapshot *ViewerSnapshot) {
	snapshot.Sessions.Rows.GetMut("session-1").PromptImagesSupported = true
}

func serdeString(t *testing.T, value any) string {
	t.Helper()
	return marshalToString(t, value)
}

func TestBrowserAttachmentUploadReturnsAStoredReferenceWithoutInlineBytes(t *testing.T) {
	if !inIsolatedStore(t, "TestBrowserAttachmentUploadReturnsAStoredReferenceWithoutInlineBytes") {
		return
	}
	app := newViewerApp(t, nil, imageCapable, nil)
	cookie := loginCookie(t, app.handler)
	data, err := base64.StdEncoding.DecodeString(validImageBase64)
	if err != nil {
		t.Fatal(err)
	}
	for _, credential := range []map[string]string{cookieHeader(cookie), bearerHeader("test-api-token")} {
		headers := map[string]string{"Content-Type": "image/png"}
		for name, value := range credential {
			headers[name] = value
		}
		response := request(app.handler, http.MethodPost, "/api/v1/sessions/session-1/attachments", headers, string(data))
		if response.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200: %s", response.Code, response.Body)
		}
		var image ViewerPromptImage
		if err := json.Unmarshal(response.Body.Bytes(), &image); err != nil {
			t.Fatal(err)
		}
		if image.DataBase64 != "" {
			t.Fatal("the upload answered inline bytes")
		}
		if image.Attachment == nil {
			t.Fatal("upload should return a reference")
		}
		reference := image.Attachment
		if reference.MimeType != "image/png" || reference.Width != 1 || reference.Height != 1 {
			t.Fatalf("reference = %+v, want a 1x1 png", reference)
		}
		if reference.Size > 700*1024 {
			t.Fatalf("size = %d, want at most 700 KiB", reference.Size)
		}
	}
}

func TestTerminalUploadCanStageBeforeImageCapabilityIsPublished(t *testing.T) {
	if !inIsolatedStore(t, "TestTerminalUploadCanStageBeforeImageCapabilityIsPublished") {
		return
	}
	options := detachedOptions(t).withTestCredentials("123456", []byte(testCookieKey))
	options.SetLoopbackToken("test-direct-token")
	app := serve(options)
	cookie := loginCookie(t, app)
	data, err := base64.StdEncoding.DecodeString(sampleValidImage().DataBase64)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		id         string
		credential map[string]string
		expected   int
	}{
		{"session-1", cookieHeader(cookie), http.StatusBadRequest},
		{"session-1", bearerHeader("test-direct-token"), http.StatusOK},
		{"starting-session", bearerHeader("test-direct-token"), http.StatusOK},
	} {
		headers := map[string]string{"Content-Type": "image/png"}
		for name, value := range test.credential {
			headers[name] = value
		}
		response := request(app, http.MethodPost, "/api/v1/sessions/"+test.id+"/attachments", headers, string(data))
		if response.Code != test.expected {
			t.Fatalf("%s: status = %d, want %d: %s", test.id, response.Code, test.expected, response.Body)
		}
		if test.expected == http.StatusOK {
			var image ViewerPromptImage
			if err := json.Unmarshal(response.Body.Bytes(), &image); err != nil {
				t.Fatal(err)
			}
			attachments, err := core.AttachmentStoreController(test.id)
			if err != nil {
				t.Fatal(err)
			}
			stored, err := attachments.Read(image.Attachment)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(stored, data) {
				t.Fatalf("%s: the stored image differs from the upload", test.id)
			}
		}
	}
}

func TestGenericAttachmentUploadChecksModeAndLimitsOnNonImageSessions(t *testing.T) {
	if !inIsolatedStore(t, "TestGenericAttachmentUploadChecksModeAndLimitsOnNonImageSessions") {
		return
	}
	app := newPlainViewerApp(t)
	cookie := loginCookie(t, app.handler)
	for _, test := range []struct {
		query    string
		bytes    []byte
		expected int
	}{
		{"?mode=file", nil, http.StatusOK},
		{"?mode=file", make([]byte, core.MaxFileBytes+1), http.StatusRequestEntityTooLarge},
		{"?mode=other", nil, http.StatusBadRequest},
		{"?mode=image", nil, http.StatusBadRequest},
	} {
		response := request(app.handler, http.MethodPost, "/api/v1/sessions/session-1/attachments"+test.query, map[string]string{
			"Cookie":             cookie,
			"X-Mjolnir-Filename": "caf%C3%A9%20%2B.txt",
			"Content-Type":       "Text/Plain; charset=utf-8",
		}, string(test.bytes))
		if response.Code != test.expected {
			t.Fatalf("%s: status = %d, want %d", test.query, response.Code, test.expected)
		}
		body := jsonBody(t, response)
		if test.expected == http.StatusOK {
			var reference core.FileAttachmentRef
			encoded, err := json.Marshal(body["file"])
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(encoded, &reference); err != nil {
				t.Fatal(err)
			}
			if reference.Filename != "café +.txt" {
				t.Fatalf("filename = %q, want %q", reference.Filename, "café +.txt")
			}
			if reference.MimeType != "text/plain" {
				t.Fatalf("mime type = %q, want text/plain", reference.MimeType)
			}
			if reference.Size != 0 {
				t.Fatalf("size = %d, want 0", reference.Size)
			}
			attachments, err := core.AttachmentStoreController("session-1")
			if err != nil {
				t.Fatal(err)
			}
			stored, err := attachments.ReadFile(&reference)
			if err != nil {
				t.Fatal(err)
			}
			if len(stored) != 0 {
				t.Fatalf("the stored file has %d bytes, want none", len(stored))
			}
		} else {
			message := "this session does not support image prompts"
			switch test.query {
			case "?mode=file":
				message = "file is too large; files must be 5 MiB or smaller"
			case "?mode=other":
				message = "unsupported attachment upload mode"
			}
			if body["error"] != message {
				t.Fatalf("%s: error = %v, want %q", test.query, body["error"], message)
			}
		}
	}
}

func TestGenericAttachmentPromptChecksSessionScopeBeforeInstallingInlineImages(t *testing.T) {
	if !inIsolatedStore(t, "TestGenericAttachmentPromptChecksSessionScopeBeforeInstallingInlineImages") {
		return
	}
	data := []byte("external session data")
	reference, err := core.NewFileAttachmentRef(data, "notes.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	other, err := core.AttachmentStoreController("other-session")
	if err != nil {
		t.Fatal(err)
	}
	if err := other.InstallFile(&reference, data); err != nil {
		t.Fatal(err)
	}
	attachments, err := core.AttachmentStoreController("session-1")
	if err != nil {
		t.Fatal(err)
	}
	app := newViewerApp(t, nil, imageCapable, nil)
	cookie := loginCookie(t, app.handler)
	prompt := func(files []core.FileAttachmentRef, images []ViewerPromptImage) string {
		return serdeString(t, ControllerActionPrompt{SessionID: "session-1", Text: "", Images: images, Files: files})
	}
	invalid := reference
	invalid.Filename = "../notes.txt"
	repeated := make([]core.FileAttachmentRef, core.MaxFiles+1)
	for i := range repeated {
		repeated[i] = reference
	}
	for _, test := range []struct {
		files   []core.FileAttachmentRef
		message string
	}{
		{[]core.FileAttachmentRef{reference}, "the file attachment is unavailable"},
		{repeated, "a prompt may contain at most 10 files"},
		{[]core.FileAttachmentRef{invalid}, ""},
	} {
		response := postAction(app.handler, cookie, prompt(test.files, []ViewerPromptImage{sampleValidImage()}))
		if response.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", response.Code)
		}
		if test.message != "" {
			if got := jsonBody(t, response)["error"]; got != test.message {
				t.Fatalf("error = %v, want %q", got, test.message)
			}
		}
		if !noAction(app.actions) {
			t.Fatal("a refused prompt reached the controller")
		}
		if _, err := os.Stat(attachments.Root()); err == nil {
			t.Fatal("refused prompt wrote an inline blob")
		}
	}

	if err := attachments.InstallFile(&reference, data); err != nil {
		t.Fatal(err)
	}
	app = newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
		snapshot.Sessions.Rows.GetMut("session-1").PromptImagesSupported = false
	}, nil)
	cookie = loginCookie(t, app.handler)
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions",
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"},
		prompt([]core.FileAttachmentRef{reference}, nil))
	action := receiveAction(t, app.actions)
	sent, ok := action.Action.(ControllerActionPrompt)
	if !ok {
		t.Fatalf("expected a prompt, got %#v", action.Action)
	}
	if len(sent.Files) != 1 || sent.Files[0] != reference {
		t.Fatalf("files = %+v, want %+v", sent.Files, reference)
	}
	if sent.Text != "" {
		t.Fatalf("text = %q, want none", sent.Text)
	}
	action.Reply.Send(AcceptedOutcome())
	if response := awaitResponse(t, done); response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}
}

// Base64 inflates an upload by a third, so two ordinary photographs pass the
// general body limit even when each one fits it. The action route carries
// prompts, so it is the route that gets the larger bound.
func TestMultiImagePromptsAreAcceptedOverTheGeneralBodyLimit(t *testing.T) {
	if !inIsolatedStore(t, "TestMultiImagePromptsAreAcceptedOverTheGeneralBodyLimit") {
		return
	}
	app := newViewerApp(t, nil, imageCapable, nil)
	cookie := loginCookie(t, app.handler)
	image := sampleValidImage()
	body := serdeString(t, ControllerActionPrompt{
		SessionID: "session-1",
		Text:      "look at these",
		Images:    []ViewerPromptImage{image, image},
	}) + strings.Repeat(" ", maxBodyBytes)
	if len(body) <= maxBodyBytes || len(body) >= maxPromptBodyBytes {
		t.Fatalf("body is %d bytes, want between %d and %d", len(body), maxBodyBytes, maxPromptBodyBytes)
	}
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions",
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"}, body)
	action := receiveAction(t, app.actions)
	action.Reply.Send(AcceptedOutcome())
	if response := awaitResponse(t, done); response.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", response.Code)
	}
}

func TestOversizedNormalizedInlineImagePromptWritesNoBlobs(t *testing.T) {
	if !inIsolatedStore(t, "TestOversizedNormalizedInlineImagePromptWritesNoBlobs") {
		return
	}
	app := newViewerApp(t, nil, imageCapable, nil)
	cookie := loginCookie(t, app.handler)
	empty, err := core.SerdeJSON(core.RelayCommandPrompt{Prompt: []acpschema.ContentBlock{
		{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: ""}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	commandID := "oversized-inline-image"
	body := serdeString(t, ControllerActionPrompt{
		CommandID: &commandID,
		SessionID: "session-1",
		Text:      strings.Repeat("x", core.RelayCommandByteBudget-len(empty)),
		Images:    []ViewerPromptImage{sampleValidImage()},
	})
	response := postAction(app.handler, cookie, body)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", response.Code)
	}
	if message, _ := jsonBody(t, response)["error"].(string); !strings.HasPrefix(message, "prompt is too large") {
		t.Fatalf("error = %q, want one that starts with \"prompt is too large\"", message)
	}
	attachments, err := core.AttachmentStoreController("session-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(attachments.Root()); err == nil {
		t.Fatal("size refusal created an attachment store")
	}
}

func TestViewerPromptReturnsTheWorkerQueueRefusalAsConflict(t *testing.T) {
	app := newPlainViewerApp(t)
	cookie := loginCookie(t, app.handler)
	done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions",
		map[string]string{"Cookie": cookie, "Content-Type": "application/json"},
		`{"action":"prompt","session_id":"session-1","command_id":"viewer-full-queue","text":"do the work","images":[]}`)
	action := receiveAction(t, app.actions)
	const message = "The session queue is full. Wait for queued prompts to run or remove queued input, then try again."
	action.Reply.Send(ActionOutcomeRefused{Refusal: core.RefusalPrecondition(message)})
	response := awaitResponse(t, done)
	if response.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", response.Code)
	}
	if got := jsonBody(t, response)["error"]; got != message {
		t.Fatalf("error = %v, want %q", got, message)
	}
}

func TestABodyOverThePromptLimitIsStillRefused(t *testing.T) {
	app := newViewerApp(t, nil, imageCapable, nil)
	cookie := loginCookie(t, app.handler)
	body := serdeString(t, ControllerActionPrompt{
		SessionID: "session-1",
		Images:    []ViewerPromptImage{sampleImage(maxPromptBodyBytes)},
	})
	if len(body) <= maxPromptBodyBytes {
		t.Fatalf("body is %d bytes, want more than %d", len(body), maxPromptBodyBytes)
	}
	response := postAction(app.handler, cookie, body)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", response.Code)
	}
}

func TestMalformedImagePayloadsNeverReachTheController(t *testing.T) {
	for _, test := range []struct {
		data, mime    string
		width, height uint32
	}{
		{"aW1hZ2U=", "text/plain", 32, 24},
		{"aW1hZ2U=", "image/png", 0, 24},
		{"not base64!", "image/png", 32, 24},
		{"", "image/png", 32, 24},
	} {
		app := newViewerApp(t, nil, imageCapable, nil)
		cookie := loginCookie(t, app.handler)
		body := serdeString(t, ControllerActionPrompt{
			SessionID: "session-1",
			Images:    []ViewerPromptImage{{DataBase64: test.data, MimeType: test.mime, Width: test.width, Height: test.height}},
		})
		response := postAction(app.handler, cookie, body)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("expected %q/%s %dx%d to be refused, got %d", test.data, test.mime, test.width, test.height, response.Code)
		}
		if !noAction(app.actions) {
			t.Fatal("a malformed image reached the controller")
		}
	}
}

func TestParkedTopLevelImageUploadHonorsCapability(t *testing.T) {
	if !inIsolatedStore(t, "TestParkedTopLevelImageUploadHonorsCapability") {
		return
	}
	data, err := base64.StdEncoding.DecodeString(validImageBase64)
	if err != nil {
		t.Fatal(err)
	}
	for _, supported := range []bool{true, false} {
		app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
			session := snapshot.Sessions.Rows.GetMut("session-1")
			session.State = "parked"
			session.PromptImagesSupported = supported
		}, nil)
		headers := cookieHeader(loginCookie(t, app.handler))
		headers["Content-Type"] = "image/png"
		response := request(app.handler, http.MethodPost, "/api/v1/sessions/session-1/attachments?mode=image", headers, string(data))
		want := http.StatusBadRequest
		if supported {
			want = http.StatusOK
		}
		if response.Code != want {
			t.Fatalf("supported=%v: status %d: %s", supported, response.Code, response.Body)
		}
	}
}

func TestParkedTopLevelImagePromptHonorsCapability(t *testing.T) {
	if !inIsolatedStore(t, "TestParkedTopLevelImagePromptHonorsCapability") {
		return
	}
	for _, supported := range []bool{true, false} {
		app := newViewerApp(t, nil, func(snapshot *ViewerSnapshot) {
			session := snapshot.Sessions.Rows.GetMut("session-1")
			session.State = "parked"
			session.PromptImagesSupported = supported
		}, nil)
		cookie := loginCookie(t, app.handler)
		body := serdeString(t, ControllerActionPrompt{SessionID: "session-1", Text: "look", Images: []ViewerPromptImage{sampleValidImage()}})
		if !supported {
			response := postAction(app.handler, cookie, body)
			if response.Code != http.StatusBadRequest || !noAction(app.actions) {
				t.Fatalf("unsupported: %d %s", response.Code, response.Body)
			}
			continue
		}
		done := startViewerRequest(app.handler, http.MethodPost, "/api/v1/actions", map[string]string{"Cookie": cookie, "Content-Type": "application/json"}, body)
		action := receiveAction(t, app.actions)
		if prompt, ok := action.Action.(ControllerActionPrompt); !ok || len(prompt.Images) != 1 {
			t.Fatalf("action: %#v", action.Action)
		}
		action.Reply.Send(AcceptedOutcome())
		if response := awaitResponse(t, done); response.Code != http.StatusAccepted {
			t.Fatalf("status %d: %s", response.Code, response.Body)
		}
	}
}
