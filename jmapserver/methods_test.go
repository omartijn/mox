package jmapserver

import (
	"testing"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

func TestComputeChanges(t *testing.T) {
	defer testSetup(t)()

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	// Records 1-3 changed at modseq 5, record 4 at modseq 6. Since state 2.
	records := []changeRecord{
		{1, 1, 5, false},
		{2, 3, 5, false},
		{3, 4, 5, true},
		{4, 6, 6, false},
	}

	compute := func(limit changesLimit) (r changesResult, errType string) {
		t.Helper()
		defer func() {
			x := recover()
			if x == nil {
				return
			}
			merr, ok := x.(jmap.MethodError)
			if !ok {
				panic(x)
			}
			errType = merr.Type
		}()
		err := acc.DB.Read(ctxbg, func(tx *bstore.Tx) error {
			r = xcomputeChanges(tx, acc, records, false, 2, 6, limit, prefixMailbox)
			return nil
		})
		tcheckf(t, err, "read")
		return
	}

	// All changes fit.
	r, errType := compute(changesLimit{max: 10})
	tcompare(t, errType, "")
	tcompare(t, r, changesResult{[]string{"m2", "m4"}, []string{"m1"}, []string{}, 6, false})

	// Changes with the same modseq cannot be split. If the client did not ask for a
	// maximum, we return them all, more than the server limit.
	r, errType = compute(changesLimit{max: 1})
	tcompare(t, errType, "")
	tcompare(t, r, changesResult{[]string{"m2"}, []string{"m1"}, []string{}, 5, true})

	// Also if the server limit is lower than what the client asked for.
	r, errType = compute(changesLimit{max: 1, client: 2})
	tcompare(t, errType, "")
	tcompare(t, r, changesResult{[]string{"m2"}, []string{"m1"}, []string{}, 5, true})

	// But not if the client asked for fewer.
	_, errType = compute(changesLimit{max: 1, client: 1})
	tcompare(t, errType, jmap.ErrorCannotCalculateChanges)
}
