package ui

import (
	"errors"
	"testing"
)

// cutRedis is a connection whose list holds three keys of seven.
func cutRedis(t *testing.T) *harness {
	h := newHarness(t, nil)
	h.a.d.NoTimers = true
	h.fake.editor, h.fake.dialect, h.fake.limit = "redis", "redis", 3
	h.fake.objs = keys("counter", "user:1:name", "user:2:name")
	h.fake.hidden = keys("far:away", "far:Off", `far:o"ne two`, "User:99:name", "zzz")
	h.press("enter")
	return h
}

func TestCutListSaysSoAndTheFilterAsksTheServer(t *testing.T) {
	h := cutRedis(t)
	h.want("3 of 8 keys listed")
	h.want("Keys (3 of 8)")
	h.want("2+") // the folder user holds more than the list shows
	h.press("/")
	h.typeText("AWAY")
	h.want("far:away")
	h.press("enter", "enter")
	if tt, ok := h.a.ws().tab().(*tableTab); !ok || tt.ref.Name != "far:away" {
		t.Fatalf("the found key does not open:\n%s", h.screen())
	}
	sb := h.a.ws().sb
	h.a.ws().focusSB = true
	h.press("esc")
	h.want("Keys (7 of 8)") // what was found stays in the list
	h.want("far:away")
	if n := len(h.fake.finds); n != 4 || h.fake.finds[3] != "AWAY" {
		t.Errorf("searches: %q", h.fake.finds)
	}
	h.press("/")
	h.typeText("far:*") // the box's own matching finds nothing for a pattern
	if rows := sb.rows(); len(rows) != 3 {
		t.Errorf("pattern: %d rows\n%s", len(rows), h.screen())
	}
	h.fake.found.More = true
	h.typeText("o")
	h.want("matches only")
	h.fake.found.More, h.fake.failFind = false, errors.New("NOPERM")
	h.typeText("x")
	h.want("search failed: NOPERM")
	h.press("esc")
	h.want("keys listed")
}

func TestWholeListIsNotSearched(t *testing.T) {
	h := cutRedis(t)
	h.fake.hidden = nil
	h.press("r")
	h.want("Keys (3)")
	h.wantNot("listed")
	h.press("/")
	h.typeText("user")
	if len(h.fake.finds) != 0 {
		t.Errorf("asked the server for %q", h.fake.finds)
	}
	h.typeText("*")
	if len(h.fake.finds) != 1 { // only the server reads patterns
		t.Errorf("searches: %q", h.fake.finds)
	}
}

func TestStaleSearchIsDropped(t *testing.T) {
	h := cutRedis(t)
	sb := h.a.ws().sb
	sb.q.Set("far")
	old := sb.findInList()
	sb.q.Set("farx")
	sb.findInList()
	h.pump(old)
	if len(sb.objs) != 3 || !sb.find.busy {
		t.Errorf("an answer to the earlier text was taken: %d keys, busy %v", len(sb.objs), sb.find.busy)
	}
}

func TestPinnedKeyOutsideTheList(t *testing.T) {
	h := cutRedis(t)
	h.a.d.State.TogglePin(h.a.ws().conn.Name, "far:away")
	h.want("Pinned")
	h.want("far:away")
	h.a.d.State.Touch(h.a.ws().conn.Name, ".counter") // as opening it does
	h.want("Recent")
}

func TestOpenAnythingFindsUnlistedKeys(t *testing.T) {
	h := cutRedis(t)
	h.run("open_anything")
	h.typeText("far:away")
	h.want("far:away")
	h.press("enter")
	if tt, ok := h.a.ws().tab().(*tableTab); !ok || tt.ref.Name != "far:away" {
		t.Fatalf("not opened:\n%s", h.screen())
	}
}
