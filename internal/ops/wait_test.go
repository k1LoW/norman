package ops

import (
	"testing"

	"github.com/k1LoW/norman/internal/job"
	"github.com/k1LoW/norman/internal/ledger"
)

// A job listed as external that failed before its history was read is reported as failed, so
// the failure's id is never recorded as an external item and hidden by --known.
func TestViewItemsTakeTheStateFromTheView(t *testing.T) {
	id := "0195f000-0000-7000-8000-000000000001"
	failed := &ledger.Event{Type: ledger.EvIssueFailed, ID: "0195f000-0000-7000-8000-0000000000f1", Job: id}
	v := job.Build(&ledger.Issue{ID: id, Workflow: "p", State: ledger.StateFailed}, ledger.MainRef, "head",
		[]ledger.EventCommit{{Event: failed}})
	items := viewItems(v)
	if len(items) != 1 || items[0].Kind != ledger.StateFailed || items[0].ID != id+"@"+failed.ID {
		t.Fatalf("want one failed item named by its issue.failed, got %v", items)
	}
}
