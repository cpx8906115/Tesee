package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/cpx8906115/Tesee/internal/store"
	"github.com/cpx8906115/Tesee/internal/testdb"
)

// The touch trigger (migration v16) keeps updated_at honest for
// app UPDATEs that never set it, and preserves explicit values
// (sync merge / LWW write the source timestamp verbatim).
func TestTouchUpdatedAtTrigger(t *testing.T) {
	st, err := store.Open(context.Background(), testdb.DSN(t), 4)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	var libID, itemID int64
	err = st.Pool().QueryRow(ctx,
		`INSERT INTO libraries(name,type) VALUES('电影','movies') RETURNING id`).Scan(&libID)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-24 * time.Hour)
	err = st.Pool().QueryRow(ctx,
		`INSERT INTO items(library_id,type,name,path,updated_at)
		 VALUES($1,'movie','甲','/x.strm',$2) RETURNING id`, libID, old).Scan(&itemID)
	if err != nil {
		t.Fatal(err)
	}
	// Update that ignores updated_at -> trigger bumps it.
	if _, err := st.Pool().Exec(ctx,
		`UPDATE items SET missing_rounds=1 WHERE id=$1`, itemID); err != nil {
		t.Fatal(err)
	}
	var got time.Time
	if err := st.Pool().QueryRow(ctx,
		`SELECT updated_at FROM items WHERE id=$1`, itemID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if time.Since(got) > time.Minute {
		t.Fatalf("updated_at not bumped by trigger: %v", got)
	}
	// Explicit updated_at is preserved verbatim.
	if _, err := st.Pool().Exec(ctx,
		`UPDATE items SET name='乙', updated_at=$2 WHERE id=$1`, itemID, old); err != nil {
		t.Fatal(err)
	}
	if err := st.Pool().QueryRow(ctx,
		`SELECT updated_at FROM items WHERE id=$1`, itemID).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if !got.Equal(old.Truncate(time.Microsecond)) {
		t.Fatalf("explicit updated_at overwritten: got %v want %v", got, old)
	}
}
