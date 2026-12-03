// Checks the port of croner 4.0.3 against next occurrences recorded from croner.

package worker

import (
	"bufio"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// TestCronNextOccurrencesMatchCroner runs every case recorded from croner
// 4.0.3 (testdata/croner_next_occurrences.tsv): mj-claude's parse, then
// repeated next-occurrence searches in the case's zone, each from the
// instant before. The cases cover the expression forms croner documents,
// its own DST and calendar tests in their zones, and both 2026 daylight
// saving transitions in America/New_York and Europe/London.
func TestCronNextOccurrencesMatchCroner(t *testing.T) {
	file, err := os.Open("testdata/croner_next_occurrences.tsv")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	cases := 0
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "#") {
			continue
		}
		cases++
		fields := strings.Split(line, "\t")
		if len(fields) != 4 {
			t.Fatalf("malformed case %q", line)
		}
		zone, start, want := fields[0], fields[2], fields[3]
		var expression string
		if err := json.Unmarshal([]byte(fields[1]), &expression); err != nil {
			t.Fatal(err)
		}
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		at, err := time.Parse(time.RFC3339Nano, start)
		if err != nil {
			t.Fatal(err)
		}
		wantInstants, wantErr, _ := strings.Cut(want, "ERR ")
		count := len(strings.Fields(wantInstants))
		var got []string
		schedule, err := claudeMCPCronParse(expression)
		for err == nil && len(got) < count {
			at, err = schedule.findNextOccurrence(at, false, loc)
			if err == nil {
				got = append(got, at.In(loc).Format("2006-01-02T15:04:05-07:00"))
			}
		}
		if err == nil && wantErr != "" {
			_, err = schedule.findNextOccurrence(at, false, loc)
		}
		result := strings.Join(got, " ")
		if err != nil {
			result = strings.TrimSpace(result + " ERR " + err.Error())
		}
		if result != want {
			t.Errorf("%s %q from %s:\n got %s\nwant %s", zone, expression, start, result, want)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if cases == 0 {
		t.Fatal("no cases")
	}
}
