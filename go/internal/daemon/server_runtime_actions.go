// Port of mj-daemon/src/server_runtime/actions.rs.

package daemon

import (
	"context"

	"github.com/BrokkAi/acp-go/schema"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func requestPhoneActionCancellation(sessionID string, actionSessions map[uint64]string, actionCancellations map[uint64]phoneActionControl) bool {
	panic("unported: mj-daemon/src/server_runtime/actions.rs request_phone_action_cancellation")
}

func trackStartedPhoneSession(activeActions map[string]struct{}, actionSessions map[uint64]string, actionID uint64, sessionID string) error {
	panic("unported: mj-daemon/src/server_runtime/actions.rs track_started_phone_session")
}

type phoneActionServices struct {
	sessions      *sessionruntime.SessionManagerControl
	daemonRuntime *RuntimeState
}

// The creation title and the rename a New action starts with. A phone that
// supplies no title gets the title the terminal would have derived, so a
// session started from either surface reads the same way in both. Only a
// title the person typed is a rename: the derived one must not hide the name
// the harness gives the session.
func newSessionTitles(title *string, projectDirectory *string, bundleID string, profileID string) (string, *string) {
	panic("unported: mj-daemon/src/server_runtime/actions.rs new_session_titles")
}

// Record a prompt a person is sending through the web viewer or the HTTP
// API, before it is submitted; see `mj_controller::database::record_user_prompt`.
// A failure to record does not stop the prompt, so it is logged.
func recordUserPrompt(ctx context.Context, sessionID string, commandID string, text string) {
	panic("unported: mj-daemon/src/server_runtime/actions.rs record_user_prompt")
}

func preparePhonePrompt(text string, images []server.ViewerPromptImage, files []core.FileAttachmentRef) ([]schema.ContentBlock, string, error) {
	panic("unported: mj-daemon/src/server_runtime/actions.rs prepare_phone_prompt")
}

func applyPhoneAction(ctx context.Context, controllerArg *controller.Controller, services phoneActionServices, action server.ControllerAction, actionID uint64, started *core.Unbounded[phoneActionStarted], control *phoneActionControl) error {
	panic("unported: mj-daemon/src/server_runtime/actions.rs apply_phone_action")
}

func finishPhoneLifecycle(reply client.LifecycleCompletion) error {
	panic("unported: mj-daemon/src/server_runtime/actions.rs finish_phone_lifecycle")
}
