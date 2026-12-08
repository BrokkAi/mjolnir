// Port of mj-core/src/state/handback_machine/bounded_journal.rs.
//
// A fixed-size map for scenarios with keys 1 and 2.

package core

// hbOptU8 is Option<u8>.
type hbOptU8 struct {
	value uint8
	some  bool
}

func hbSome(value uint8) hbOptU8 { return hbOptU8{value: value, some: true} }

func (o hbOptU8) isNone() bool { return !o.some }

// hbJournal is Journal: [Option<u8>; 3].
type hbJournal [3]hbOptU8

func (j hbJournal) get(key uint8) (uint8, bool) {
	entry := j[key]
	return entry.value, entry.some
}

func (j hbJournal) containsKey(key uint8) bool { return j[key].some }

func (j *hbJournal) insert(key, value uint8) { j[key] = hbSome(value) }

func (j *hbJournal) remove(key uint8) { j[key] = hbOptU8{} }

func (j *hbJournal) clear() { *j = hbJournal{} }

func (j hbJournal) isEmpty() bool {
	for _, entry := range j {
		if entry.some {
			return false
		}
	}
	return true
}

// values is Journal::values: the present values in key order.
func (j hbJournal) values() []uint8 {
	var values []uint8
	for _, entry := range j {
		if entry.some {
			values = append(values, entry.value)
		}
	}
	return values
}
