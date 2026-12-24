//go:build !race

// The canary compiles with CGO_ENABLED=0 and default flags, bypassing race
// caches. It runs in the static CI job and every non-race lane.

package chat

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// TestFormAndDialogCoresStayInChat compiles a package that declares Forms and
// Dialogs of its own id types, with the compiler's default optimization and
// inlining, and checks that it only calls the non-generic cores: none of
// their bodies is compiled into it, and each is reached through a call. A
// core method that stops being //go:noinline gets inlined into the
// per-id-type shell, so every package that declares a Form compiles it again;
// the call to it then disappears from the canary's archive.
func TestFormAndDialogCoresStayInChat(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	goTool := func(args ...string) []byte {
		t.Helper()
		command := exec.Command("go", args...)
		command.Dir = root
		// The canary is judged as the compiler builds it by default. A persisted
		// `go env -w GOFLAGS=...` (for instance -gcflags=all=-l, which stops
		// inlining and hides a removed //go:noinline) applies unless GOFLAGS is
		// set to something, and an empty value counts as unset. So GOFLAGS is
		// overridden with a flag that changes nothing here, while GOENV, and
		// with it GOPROXY, GOMODCACHE and GOTOOLCHAIN, stays as the user set it.
		var env []string
		for _, entry := range os.Environ() {
			name, _, _ := strings.Cut(entry, "=")
			if strings.EqualFold(name, "GOFLAGS") || strings.EqualFold(name, "CGO_ENABLED") {
				continue
			}
			env = append(env, entry)
		}
		command.Env = append(env, "GOFLAGS=-buildvcs=false", "CGO_ENABLED=0")
		output, err := core.Capture(t.Context(), command)
		if err != nil {
			t.Fatalf("go %s: %v", strings.Join(args, " "), err)
		}
		if !output.Status.Success() {
			t.Fatalf("go %s: %s\n%s", strings.Join(args, " "), output.Status, output.Stderr)
		}
		return output.Stdout
	}
	archive := strings.TrimSpace(string(goTool(
		"list", "-export", "-f", "{{.Export}}", "./internal/chat/testdata/formcanary",
	)))
	if archive == "" {
		t.Fatal("go list -export returned no archive")
	}
	defined := map[string]bool{}
	referenced := map[string]bool{}
	scanner := bufio.NewScanner(bytes.NewReader(goTool("tool", "nm", archive)))
	scanner.Buffer(make([]byte, 0, 1<<20), 1<<20)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		symbolType, name := fields[len(fields)-2], fields[len(fields)-1]
		const prefix = "github.com/BrokkAi/mjolnir/go/internal/chat."
		name, ok := strings.CutPrefix(name, prefix)
		if !ok {
			continue
		}
		switch symbolType {
		case "T", "t":
			defined[name] = true
		case "U":
			referenced[name] = true
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}

	var cores []string
	for _, method := range []string{
		"BeginUpdate", "BeginFrame", "Viewport", "RevealFocused", "SetFieldUsesVerticalKeys",
		"SetDefaultAction", "IsDefaultAction", "SetListActivation", "SetListKeepsPageKeys", "SetListContents",
		"SetSharedListIdentity", "ControlArea", "Register", "RegisterDismiss", "RegisterColumns",
		"Declare", "DeclareWithEnabled", "Clear", "SetRowEnabled", "ResetGeometry", "EndFrame",
		"Focused", "Focus", "Contains", "Handle", "HandleAt", "CapturesPointer", "CancelPointer",
		"IsEnabled", "IsFocused", "IsArmed", "DismissIsArmed", "Selected", "ListOffset",
		"SetSelected", "Clone", "Equal", "String",
	} {
		cores = append(cores, "(*formCore)."+method)
	}
	for _, method := range []string{
		"trackDraftPart", "setDismissalScope", "forgetDraftPart", "setActionRole",
		"renderActionsAligned", "renderActionsStacked", "renderActionsInert", "splitActions",
		"renderActionsStackedInert", "setSubmit", "confirmationOpen", "withholdsInput", "requestDismissal",
		"handle", "renderConfirmation", "declareActions", "clone", "equal",
	} {
		cores = append(cores, "(*dialogCore)."+method)
	}
	cores = append(cores,
		"buttonRender", "buttonRenderAligned", "buttonRowRender", "buttonRowRenderAligned",
		"buttonColumnWidth", "buttonColumnSplit", "buttonColumnRender", "buttonColumnRenderAligned",
		"textFieldRender", "textFieldRenderUnderlined", "textFieldRenderMultiline",
		"textFieldRenderInline", "pathFieldRender", "pathFieldRenderWithin", "checkboxRender",
		"comboBoxRender", "choiceListRender", "choiceListRenderWindowed",
		"choiceListRenderWrapped", "choiceListRenderWithRows", "tabStripRender",
		"tabStripRenderEnabled", "dismissibleModalTitle",
	)
	for _, core := range cores {
		if defined[core] {
			t.Errorf("%s is compiled into the canary's package; a downstream package would compile its own copy", core)
		}
		if !referenced[core] {
			t.Errorf("%s is never called from the canary's package: its shell inlined the body (is it //go:noinline?) or no longer calls it", core)
		}
	}
	// Whatever else leaks, no formCore or dialogCore method body may.
	for name := range defined {
		if strings.HasPrefix(name, "(*formCore).") || strings.HasPrefix(name, "(*dialogCore).") {
			t.Errorf("%s is compiled into the canary's package", name)
		}
	}
	// The canary instantiates real shells, or the checks above prove nothing.
	if len(defined) == 0 {
		t.Fatal("the canary archive defines no chat symbols")
	}
	shells := 0
	for name := range defined {
		if strings.HasPrefix(name, "(*Form[") || strings.HasPrefix(name, "(*Dialog[") {
			shells++
		}
	}
	if shells == 0 {
		t.Fatal("the canary archive holds no Form or Dialog shell")
	}
}
