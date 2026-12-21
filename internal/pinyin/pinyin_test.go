package pinyin

import "testing"

func TestInitialsAndMatch(t *testing.T) {
	if got := Initials("大夏守墓人"); got != "dxsmr" {
		t.Fatalf("Initials = %q, want dxsmr", got)
	}
	if MatchPositions(Positions("大夏守墓人"), "dxsmr") != 2 {
		t.Fatal("prefix match failed")
	}
	if MatchPositions(Positions("斗破苍穹剧场版"), "dpcq") != 2 {
		t.Fatal("prefix match 2 failed")
	}
	if MatchPositions(Positions("大夏守墓人"), "smr") != 1 {
		t.Fatal("substring match failed")
	}
	if MatchPositions(Positions("大夏守墓人"), "xyz") != 0 {
		t.Fatal("false match")
	}
}
