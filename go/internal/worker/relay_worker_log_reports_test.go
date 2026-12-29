package worker

import (
	"bufio"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWorkerLogRelayPaging(t *testing.T) {
	root := t.TempDir()
	relay := runtimeRelayCell(t, root, "1.0.0")
	dir := filepath.Join(root, "worker-errors")
	runtimeRelayMkdirAll(t, dir)
	id := func(i int) string { return fmt.Sprintf("%032x", i) }
	path := func(i int) string { return filepath.Join(dir, id(i)+".json") }
	write := func(i int, r core.RelayWorkerLogReport) {
		data, err := core.SerdeJSON(r)
		runtimeRelayMust(t, err)
		runtimeRelayWriteFile(t, path(i), data)
	}
	unknown := filepath.Join(dir, "unknown.json")
	runtimeRelayWriteFile(t, unknown, []byte("unknown"))
	runtimeRelayWriteFile(t, path(1), []byte("bad"))
	write(2, core.RelayWorkerLogReport{Nonce: id(3)})
	write(3, core.RelayWorkerLogReport{Nonce: id(3), Function: strings.Repeat("\u2028", core.MaxFrameBytes/6+1)})
	write(4, core.RelayWorkerLogReport{Nonce: id(4), Function: strings.Repeat("\u2028", (core.MaxFrameBytes-1024)/6)})
	write(5, core.RelayWorkerLogReport{Nonce: id(5), Function: strings.Repeat("x", 2048)})
	client, task := runtimeRelayServeClient(t, relay)
	other, otherTask := runtimeRelayServeClient(t, relay)
	defer func() {
		client.Close()
		other.Close()
		runtimeRelayJoinOk(t, task, "log")
		runtimeRelayJoinOk(t, otherTask, "status")
	}()
	lines, otherLines := bufio.NewReader(client), bufio.NewReader(other)
	request := func(r core.RelayRequest) core.RelayRequestEnvelope {
		return core.RelayRequestEnvelope{RequestID: "logs", ProtocolVersion: core.RelayProtocolVersion, Request: r}
	}
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	hook := sync.OnceFunc(func() { close(entered); <-release })
	workerLogReadHook.Store(&hook)
	defer workerLogReadHook.Store(nil)
	runtimeRelaySend(t, client, request(core.RelayRequestWorkerLogReports{Acknowledge: []string{}}))
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("no read")
	}
	runtimeRelayOk(t, runtimeRelayExchange(t, otherLines, other, request(core.RelayRequestStatus{})), "status during log read")
	unblock()
	page := func(lines *bufio.Reader) core.RelayResponsePayloadWorkerLogReports {
		line, ok := runtimeRelayNextLine(t, lines)
		if !ok || len(line)+1 > core.MaxFrameBytes {
			t.Fatalf("frame size %d", len(line))
		}
		return runtimeRelayOk(t, runtimeRelayDecode(t, line), "log page").(core.RelayResponsePayloadWorkerLogReports)
	}
	first := page(lines)
	if len(first.Reports) != 1 || first.Reports[0].Nonce != id(4) || !runtimeRelayExists(unknown) {
		t.Fatal("first page or unknown file")
	}
	for i := 1; i <= 3; i++ {
		if runtimeRelayExists(path(i)) {
			t.Fatalf("bad report %d retained", i)
		}
	}
	runtimeRelaySend(t, client, request(core.RelayRequestWorkerLogReports{After: id(4), Acknowledge: []string{}}))
	second := page(lines)
	if len(second.Reports) != 1 || second.Reports[0].Nonce != id(5) {
		t.Fatal("cursor skipped later report")
	}
	ack := request(core.RelayRequestWorkerLogReports{Acknowledge: []string{id(4)}})
	runtimeRelaySend(t, client, ack)
	runtimeRelaySend(t, other, ack)
	if len(page(lines).Acknowledged)+len(page(otherLines).Acknowledged) != 1 || runtimeRelayExists(path(4)) {
		t.Fatal("expected exactly one acknowledgement")
	}
}
