package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestConcurrentFirstOracleRegistrationsAdmitOnlyOneOracle(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatalf("base = %#v, %v", base, err)
	}
	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	results := make([]error, 2)
	var done sync.WaitGroup
	for i := range 2 {
		done.Go(func() {
			relation := core.DeepClone(*base)
			relation.Kind = core.SubagentKindOracle
			relation.ChildSessionID = fmt.Sprintf("oracle-%d", i+1)
			relation.RequestKey = fmt.Sprintf("first-%d", i+1)
			session := apiParentRecord(relation.ChildSessionID, "helper")
			ready <- struct{}{}
			<-start
			results[i] = store.SaveSubagentSession(&session, &relation)
		})
	}
	<-ready
	<-ready
	close(start)
	done.Wait()
	success := 0
	already := false
	for _, err := range results {
		if err == nil {
			success++
		} else {
			var live store.OracleAlreadyLive
			if errors.As(err, &live) {
				already = true
			}
		}
	}
	if success != 1 || !already {
		t.Fatalf("results = %v", results)
	}
}

func TestAnOracleReportNamesAskOracleForTheRestAndNeverSendMessage(t *testing.T) {
	progress := settledChildProgress(core.ReportStateDelivered{Message: "answer"})
	long := strings.Repeat("x", core.MaxAdvisorHandbackChars+10)
	truncated := waitAgentEntry("c1", "completed", &long, true, &progress, true).(*jsonvalue.Object)
	oracle, _ := truncated.Get("oracle")
	cut, _ := truncated.Get("truncated")
	raw, _ := truncated.Get("output")
	output, ok := raw.(string)
	if oracle != true || cut != true || !ok || !strings.Contains(output, "10 more characters") || !strings.Contains(output, "ask_oracle") || strings.Contains(output, "send_message") {
		t.Fatalf("truncated = %#v", truncated)
	}
	complete := strings.Repeat("é", 65536)
	delivered := waitAgentEntry("c1", "completed", &complete, true, &progress, true).(*jsonvalue.Object)
	outputRaw, _ := delivered.Get("output")
	if outputRaw != complete {
		t.Fatal("complete Unicode output changed")
	}
	if _, ok := delivered.Get("truncated"); ok {
		t.Fatalf("complete = %#v", delivered)
	}
	done := "done"
	answered := waitAgentEntry("c1", "completed", &done, true, &progress, true).(*jsonvalue.Object)
	answered.Set("task_name", "oracle")
	encoded, err := json.Marshal(answered)
	if err != nil {
		t.Fatal(err)
	}
	var report core.SubagentFinishedReport
	if err := json.Unmarshal(encoded, &report); err != nil {
		t.Fatal(err)
	}
	if !report.Oracle {
		t.Fatalf("report = %#v", report)
	}
	failed := waitAgentEntry("c1", "failed", nil, true, &progress, true).(*jsonvalue.Object)
	oracle, _ = failed.Get("oracle")
	if oracle != true {
		t.Fatalf("failed = %#v", failed)
	}
}

func TestConcurrentPoolOracleRegistrationsAdmitBothMembers(t *testing.T) {
	if !isolatedTestStore(t, apiTestsModule) {
		return
	}
	storeParentAndChild(t, "child-1")
	base, err := store.LoadSubagent("child-1")
	if err != nil || base == nil {
		t.Fatalf("base = %#v, %v", base, err)
	}
	round, _, err := store.OpenOraclePoolRound("parent-1", "pool-question", []core.SubagentChoice{{Model: "one"}, {Model: "two"}})
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	results := make([]error, 2)
	var done sync.WaitGroup
	for i := range 2 {
		done.Go(func() {
			relation := core.DeepClone(*base)
			relation.Kind = core.SubagentKindOracle
			relation.ChildSessionID = fmt.Sprintf("pool-oracle-%d", i+1)
			relation.RequestKey = round.Members[i].DispatchKey
			session := apiParentRecord(relation.ChildSessionID, "helper")
			ready <- struct{}{}
			<-start
			results[i] = store.SaveSubagentSession(&session, &relation)
		})
	}
	<-ready
	<-ready
	close(start)
	done.Wait()
	for _, err := range results {
		if err != nil {
			t.Fatalf("pool registration results = %v", results)
		}
	}
	if balance, err := store.HasBalanceOracle("parent-1"); err != nil || balance {
		t.Fatalf("pool registrations mistaken for a balance oracle: %v, %v", balance, err)
	}
}
