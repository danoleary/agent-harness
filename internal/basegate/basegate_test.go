package basegate

import (
	"testing"
	"time"
)

// A red verdict can be a flake, so it is trusted only for a while; a green one
// holds for the life of its SHA.
func TestVerdictsExpireRedButNotGreen(t *testing.T) {
	now := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	v := In(t.TempDir(), func() time.Time { return now })

	if _, ok := v.Read("aaa"); ok {
		t.Fatal("an unrecorded base has no verdict")
	}
	v.Write("aaa", Verdict{Gate: "check"})
	v.Write("bbb", Verdict{})

	if got, ok := v.Read("aaa"); !ok || got.Green() || got.Gate != "check" {
		t.Errorf("Read(aaa) = %+v, %v; want the red verdict naming its gate", got, ok)
	}
	now = now.Add(RedRecheck + time.Minute)
	if _, ok := v.Read("aaa"); ok {
		t.Error("a red verdict past RedRecheck must be gated again")
	}
	if got, ok := v.Read("bbb"); !ok || !got.Green() {
		t.Errorf("Read(bbb) = %+v, %v; a green verdict does not expire", got, ok)
	}
}

// An open base-gates-red finding is told the base is green once (#311): the mark
// is per issue, and does not collide with a base SHA's verdict.
func TestToldGreenIsRecordedPerFinding(t *testing.T) {
	v := In(t.TempDir(), time.Now)

	if v.ToldGreen("#280") {
		t.Fatal("an issue never told is not told")
	}
	if err := v.MarkToldGreen("#280", "aaa"); err != nil {
		t.Fatalf("MarkToldGreen: %v", err)
	}
	if !v.ToldGreen("#280") {
		t.Error("ToldGreen(#280) = false after marking it")
	}
	if v.ToldGreen("#281") {
		t.Error("marking #280 must not mark #281")
	}
	if _, ok := v.Read("aaa"); ok {
		t.Error("the mark must not read as a verdict for the base it names")
	}
}

// The last green base is kept apart from the per-SHA verdicts: it never reads as
// one, and none is recorded until a base is marked (#497).
func TestLastGreenIsTheBaseMarkedLast(t *testing.T) {
	v := In(t.TempDir(), time.Now)
	if got := v.LastGreen(); got != "" {
		t.Fatalf("LastGreen() = %q before any base was marked, want empty", got)
	}
	if err := v.MarkLastGreen("aaa"); err != nil {
		t.Fatal(err)
	}
	if err := v.MarkLastGreen("bbb"); err != nil {
		t.Fatal(err)
	}
	if got := v.LastGreen(); got != "bbb" {
		t.Errorf("LastGreen() = %q, want the base marked last", got)
	}
	if got, ok := v.Read("last-green"); ok {
		t.Errorf("the mark read as a verdict: %+v", got)
	}
}
