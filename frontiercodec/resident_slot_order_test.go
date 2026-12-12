package frontiercodec

import (
	"bytes"
	"math"
	"math/rand"
	"testing"

	"github.com/iakinsey/delver/frontiermodel"
	"github.com/iakinsey/delver/types/message"
)

func TestResidentScalarOrderMatchesDurableKeys(t *testing.T) {
	rng := rand.New(rand.NewSource(250))
	var slots []*residentSlot
	var rows []Pending
	depths := []int{0, 1, 2147483647, 2147483648}
	for i := 0; i < 512; i++ {
		depth := rng.Intn(100000)
		if i < len(depths) {
			depth = depths[i]
		}
		seq := rng.Int63n(math.MaxInt64-1) + 1
		if i == 0 {
			seq = math.MaxInt64
		}
		uri := []string{"https://a.test/", "https://a.test.x/", "https://a.test:444/", "https://z.test/"}[i%4]
		c := frontiermodel.Candidate{Sequence: seq, State: "pending", Request: message.FetcherRequest{URI: uri, Depth: depth}}
		if i%2 != 0 {
			c.Request.Attempt = 1
		}
		row, err := candidateMetadata(CandidateRecord{ID: int64(i + 1), Candidate: c})
		if err != nil {
			t.Fatal(err)
		}
		order, err := makeResidentSlotOrder(ResidentChange{Row: row, Candidate: &c, State: "pending"})
		if err != nil {
			t.Fatal(err)
		}
		if order.raw != nil {
			t.Fatal("worker request retained encoded ordering keys")
		}
		slot := &residentSlot{id: row.ID, owner: &residentOrigin{origin: row.Origin, site: row.Site}, order: order}
		for k, name := range "bdht" {
			if !bytes.Equal(slot.orderKey(k), row.Orders[string(name)]) {
				t.Fatalf("wire mismatch i=%d strategy=%c", i, name)
			}
		}
		slots = append(slots, slot)
		rows = append(rows, row)
	}
	for i, a := range slots {
		for j, b := range slots {
			for k, name := range "bdht" {
				if !a.order.has(k) || !b.order.has(k) {
					continue
				}
				want := bytes.Compare(rows[i].Orders[string(name)], rows[j].Orders[string(name)])
				got := compareResidentSlots(a, b, k)
				if (got < 0) != (want < 0) || (got > 0) != (want > 0) {
					t.Fatalf("comparison mismatch %d/%d/%c", i, j, name)
				}
			}
		}
	}
}

func TestResidentScalarOrderMemoryAndRawFallback(t *testing.T) {
	c := frontiermodel.Candidate{Sequence: 100, State: "pending", Request: message.FetcherRequest{URI: "https://sub.example.test/path", Depth: 3}}
	row, err := candidateMetadata(CandidateRecord{ID: 1, Candidate: c})
	if err != nil {
		t.Fatal(err)
	}
	typed, err := makeResidentSlotOrder(ResidentChange{Row: row, Candidate: &c})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := makeResidentSlotOrder(ResidentChange{Row: row})
	if err != nil {
		t.Fatal(err)
	}
	a := &residentSlot{order: typed, owner: &residentOrigin{site: row.Site}}
	b := &residentSlot{order: raw, owner: &residentOrigin{site: row.Site}}
	for k := 0; k < 3; k++ {
		if compareResidentSlots(a, b, k) != 0 || compareResidentSlots(b, a, k) != 0 {
			t.Fatal("mixed representation changed order")
		}
	}
	oldBytes := int64(192)
	for _, key := range row.Orders {
		oldBytes += int64(len(key))
	}
	if slotBytes(a) >= oldBytes {
		t.Fatalf("no scheduling-state reduction: old=%d new=%d", oldBytes, slotBytes(a))
	}
	t.Logf("per pending scheduling slot: old accounting=%d scalar=%d raw fallback=%d", oldBytes, slotBytes(a), slotBytes(b))
	// Prepaid commit/rollback credits must use the representation that will
	// actually be retained, rather than the old encoded-key estimate.
	change := ResidentChange{Row: row, Candidate: &c, State: "pending"}
	state := newResidentState(1<<20, nil)
	want := slotBytes(a) + int64(512+2*len(row.Origin)+2*len(row.Site))
	if got := state.changeCharge([]ResidentChange{change}); got != want {
		t.Fatalf("prepaid charge=%d retained charge=%d", got, want)
	}
}
