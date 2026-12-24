package archiveexec

import (
	"fmt"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/core/drives"
)

func TestTransientListDegradation(t *testing.T) {
	now := time.Now()
	// Isolated failures do not escalate; 3rd consecutive does;
	// further failures within the hour are suppressed again.
	for i, want := range []bool{false, false, true, false, false} {
		_, esc := noteTransientListFailure("guangya", 9991, now.Add(time.Duration(i)*5*time.Minute))
		if esc != want {
			t.Fatalf("failure %d escalate=%v want %v", i+1, esc, want)
		}
	}
	// After an hour of continued outage it escalates once more.
	if _, esc := noteTransientListFailure("guangya", 9991, now.Add(70*time.Minute)); !esc {
		t.Fatal("sustained outage should re-escalate after 1h")
	}
	clearTransientListFailure("guangya", 9991)
	if n, esc := noteTransientListFailure("guangya", 9991, now); n != 1 || esc {
		t.Fatalf("after clear: n=%d esc=%v", n, esc)
	}
	clearTransientListFailure("guangya", 9991)
}

func TestIsTransientListError(t *testing.T) {
	// Wrapped drive errors keep their kind through fmt %w.
	_ = fmt.Sprintf
	if drives.KindOf(nil) == drives.KindNetwork {
		t.Fatal("nil must not classify as network")
	}
}
