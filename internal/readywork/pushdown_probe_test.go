package readywork

import (
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// gettingStore is a narrowingStore that counts the point reads made against
// it. The relic probes behind a narrowed read are those point reads: one Get
// per answer row a class binding serves under a work-shaped id, per earlier
// leg. On a bd-backed leg a Get that misses is two bd subprocesses, so the
// count is the cost the probes put on the backend.
type gettingStore struct {
	*narrowingStore
	gets atomic.Int64
}

func (s *gettingStore) Get(id string) (beads.Bead, error) {
	s.gets.Add(1)
	return s.narrowingStore.Get(id)
}

func newGettingStore(rows ...beads.Bead) *gettingStore {
	return &gettingStore{narrowingStore: newNarrowingStore(rows...)}
}

// bindingRows returns n unassigned ready rows under work-shaped ids. A leg built
// without ReservedPrefixes holds no reserved namespace, so every one of them is
// a row the narrowed answer's relic guard must account for.
func bindingRows(prefix string, n int, base time.Time, mutate ...func(*beads.Bead)) []beads.Bead {
	rows := make([]beads.Bead, 0, n)
	for i := range n {
		rows = append(rows, readyRow(fmt.Sprintf("%s-%03d", prefix, i), 1, base.Add(time.Duration(i)*time.Minute), mutate...))
	}
	return rows
}

// plainReference answers q over unnarrowed copies of the same rows: the answer
// every narrowed read must equal.
func plainReference(t *testing.T, workRows, graphRows []beads.Bead, q Query) []ReadyBead {
	t.Helper()
	legs := []Leg{
		testLeg("city", ignoringStore{beads.NewMemStoreFrom(0, workRows, nil)}),
		{Label: "graph", Store: ignoringStore{beads.NewMemStoreFrom(0, graphRows, nil)}, ClassBinding: true},
	}
	want, err := Read(legs, q)
	if err != nil {
		t.Fatalf("Read (plain reference): %v", err)
	}
	return want
}

// plainReadsOf counts the ready reads s answered without the unassigned
// narrowing: the reads a held relic sends plain.
func plainReadsOf(s *narrowingStore) (plain int) {
	for _, q := range s.readyQueries() {
		if !q.Unassigned {
			plain++
		}
	}
	return plain
}

// TestReadRelicProbesStopAtTheFirstHeldID pins the short circuit. One earlier
// leg holding one served id is enough to send the read plain, so once a probe
// finds its id held, the probes not yet started must not read. Here every row
// the binding serves is a relic the work leg also holds (assigned there, so the
// narrowed work read leaves its copy behind), which is the shape a migrated
// city's uncleared work store has. Before the short circuit every row was
// probed even though the first hit had already decided the answer.
func TestReadRelicProbesStopAtTheFirstHeldID(t *testing.T) {
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	const relics = 32
	workRows := bindingRows("w", relics, base, func(b *beads.Bead) { b.Assignee = "someone" })
	graphRows := bindingRows("w", relics, base)

	work, graph := newGettingStore(workRows...), newNarrowingStore(graphRows...)
	legs := []Leg{testLeg("city", work), {Label: "graph", Store: graph, ClassBinding: true}}

	q := Query{Unassigned: true}
	got, err := Read(legs, q)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if want := plainReference(t, workRows, graphRows, q); !reflect.DeepEqual(got, want) {
		t.Fatalf("narrowed answer = %+v\nwant the plain answer %+v", got, want)
	}
	gets := work.gets.Load()
	if gets == 0 {
		t.Fatal("no relic probe reached the work leg; the guard did not run")
	}
	if gets > LegFanOut {
		t.Fatalf("relic probes made %d point reads after the first held id; want at most the %d already in flight", gets, LegFanOut)
	}
	if plain := plainReadsOf(work.narrowingStore); plain == 0 {
		t.Fatal("a held relic did not send the read plain")
	}
}

// TestReadRelicProbesAreNotCapped pins that a large probe set with no held id
// keeps the narrowed answer: every probe runs and misses, and no leg is read
// plain. Going plain past some count would trade those point reads for a whole,
// unlimited ready read of every leg, which the in-process http lane can refuse
// outright past the client's unlimited-read cap.
func TestReadRelicProbesAreNotCapped(t *testing.T) {
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	workRows := bindingRows("w", 5, base)
	graphRows := bindingRows("g", 40, base)

	work, graph := newGettingStore(workRows...), newNarrowingStore(graphRows...)
	legs := []Leg{testLeg("city", work), {Label: "graph", Store: graph, ClassBinding: true}}

	q := Query{Unassigned: true}
	got, err := Read(legs, q)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if want := plainReference(t, workRows, graphRows, q); !reflect.DeepEqual(got, want) {
		t.Fatalf("answer = %+v\nwant the plain answer %+v", got, want)
	}
	if gets := work.gets.Load(); gets != int64(len(graphRows)) {
		t.Fatalf("relic probes made %d point reads; want one per served binding row (%d)", gets, len(graphRows))
	}
	if plain := plainReadsOf(work.narrowingStore); plain != 0 {
		t.Fatalf("the work leg was read plain %d times; clean probes keep the narrowed answer", plain)
	}
}

// failingGetStore is a gettingStore whose point reads fail with an error that
// is not a miss: a leg that cannot say whether it holds an id.
type failingGetStore struct{ *gettingStore }

func (s failingGetStore) Get(id string) (beads.Bead, error) {
	s.gets.Add(1)
	return beads.Bead{}, fmt.Errorf("getting %s: store unavailable", id)
}

// TestReadRelicProbeThatCannotSayCountsAsHeld pins that a probe whose leg
// cannot say whether it holds the id (an error that is not a miss) counts as
// held: the read goes plain, and the probes after it are skipped.
func TestReadRelicProbeThatCannotSayCountsAsHeld(t *testing.T) {
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	workRows := bindingRows("w", 5, base)
	graphRows := bindingRows("g", 32, base)

	work := failingGetStore{newGettingStore(workRows...)}
	graph := newNarrowingStore(graphRows...)
	legs := []Leg{testLeg("city", work), {Label: "graph", Store: graph, ClassBinding: true}}

	q := Query{Unassigned: true}
	got, err := Read(legs, q)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if want := plainReference(t, workRows, graphRows, q); !reflect.DeepEqual(got, want) {
		t.Fatalf("answer = %+v\nwant the plain answer %+v", got, want)
	}
	if plain := plainReadsOf(work.narrowingStore); plain == 0 {
		t.Fatal("a probe that could not say did not send the read plain")
	}
	if gets := work.gets.Load(); gets == 0 || gets > LegFanOut {
		t.Fatalf("relic probes made %d point reads; want at least one and at most the %d in flight when the first could not say", gets, LegFanOut)
	}
}

// TestReadRelicProbesKeepTheNarrowedAnswerWhenNoLegHoldsTheRows is the
// control: a binding serving a few work-shaped rows no earlier leg holds is
// probed once per row and keeps the narrowed answer, with no plain read.
func TestReadRelicProbesKeepTheNarrowedAnswerWhenNoLegHoldsTheRows(t *testing.T) {
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	workRows := bindingRows("w", 5, base)
	graphRows := bindingRows("g", 3, base)

	work, graph := newGettingStore(workRows...), newNarrowingStore(graphRows...)
	legs := []Leg{testLeg("city", work), {Label: "graph", Store: graph, ClassBinding: true}}

	q := Query{Unassigned: true}
	got, err := Read(legs, q)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if want := plainReference(t, workRows, graphRows, q); !reflect.DeepEqual(got, want) {
		t.Fatalf("answer = %+v\nwant the plain answer %+v", got, want)
	}
	if gets := work.gets.Load(); gets != int64(len(graphRows)) {
		t.Fatalf("relic probes made %d point reads; want one per served binding row (%d)", gets, len(graphRows))
	}
	if plain := plainReadsOf(work.narrowingStore); plain != 0 {
		t.Fatalf("the work leg was read plain %d times; nothing it holds conflicts", plain)
	}
}
