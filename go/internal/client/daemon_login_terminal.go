// Port of mj-client/src/daemon/login_terminal.rs.

// Login terminal messages shared by the HTTP client and PTY runner.

package client

import (
	"encoding/json"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// TerminalInput is what a client sends a login terminal. Externally tagged
// with the Rust variant names; Bytes is a JSON array of numbers, as serde
// writes a Vec<u8>.
//
//sumtype:decl
type TerminalInput interface {
	isTerminalInput()
}

type TerminalInputBytes struct {
	Bytes []byte
}

type TerminalInputResize struct {
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

func (TerminalInputBytes) isTerminalInput()  {}
func (TerminalInputResize) isTerminalInput() {}

func (v TerminalInputBytes) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonExternalJSON("Bytes", wiretypes.DaemonByteArrayJSON(v.Bytes))
}

func (v TerminalInputResize) MarshalJSON() ([]byte, error) {
	type plain TerminalInputResize
	body, err := wiretypes.DaemonMarshalStruct(plain(v))
	if err != nil {
		return nil, err
	}
	return wiretypes.DaemonExternalJSON("Resize", body)
}

// UnmarshalTerminalInputJSON decodes serde's externally tagged form.
func UnmarshalTerminalInputJSON(data []byte) (TerminalInput, error) {
	name, body, err := wiretypes.DaemonSplitExternal(data)
	if err != nil {
		return nil, err
	}
	switch name {
	case "Bytes":
		bytes, err := wiretypes.DaemonDecodeByteArray(body)
		if err != nil {
			return nil, err
		}
		return TerminalInputBytes{Bytes: bytes}, nil
	case "Resize":
		var v TerminalInputResize
		if err := wiretypes.DaemonDecodeStruct(body, &v, false); err != nil {
			return nil, err
		}
		return v, nil
	}
	return nil, wiretypes.DaemonUnknownVariant(name, []string{"Bytes", "Resize"})
}

// TerminalOutput is what a login terminal sends back. Externally tagged with
// the Rust variant names.
//
//sumtype:decl
type TerminalOutput interface {
	isTerminalOutput()
}

type TerminalOutputBytes struct {
	Bytes []byte
}

type TerminalOutputExited struct {
	Code uint32 `json:"code"`
}

type TerminalOutputFailed struct {
	Message string
}

func (TerminalOutputBytes) isTerminalOutput()  {}
func (TerminalOutputExited) isTerminalOutput() {}
func (TerminalOutputFailed) isTerminalOutput() {}

func (v TerminalOutputBytes) MarshalJSON() ([]byte, error) {
	return wiretypes.DaemonExternalJSON("Bytes", wiretypes.DaemonByteArrayJSON(v.Bytes))
}

func (v TerminalOutputExited) MarshalJSON() ([]byte, error) {
	type plain TerminalOutputExited
	body, err := wiretypes.DaemonMarshalStruct(plain(v))
	if err != nil {
		return nil, err
	}
	return wiretypes.DaemonExternalJSON("Exited", body)
}

func (v TerminalOutputFailed) MarshalJSON() ([]byte, error) {
	body, err := wiretypes.DaemonMarshalJSON(v.Message)
	if err != nil {
		return nil, err
	}
	return wiretypes.DaemonExternalJSON("Failed", body)
}

// UnmarshalTerminalOutputJSON decodes serde's externally tagged form.
func UnmarshalTerminalOutputJSON(data []byte) (TerminalOutput, error) {
	name, body, err := wiretypes.DaemonSplitExternal(data)
	if err != nil {
		return nil, err
	}
	switch name {
	case "Bytes":
		bytes, err := wiretypes.DaemonDecodeByteArray(body)
		if err != nil {
			return nil, err
		}
		return TerminalOutputBytes{Bytes: bytes}, nil
	case "Exited":
		var v TerminalOutputExited
		if err := wiretypes.DaemonDecodeStruct(body, &v, false); err != nil {
			return nil, err
		}
		return v, nil
	case "Failed":
		var message string
		if err := json.Unmarshal(body, &message); err != nil {
			return nil, err
		}
		return TerminalOutputFailed{Message: message}, nil
	}
	return nil, wiretypes.DaemonUnknownVariant(name, []string{"Bytes", "Exited", "Failed"})
}
