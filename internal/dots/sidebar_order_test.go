package dots

import (
	"slices"
	"testing"
)

func TestSidebarOrderLoadedLabelsOnlyForUnresolvedHandles(t *testing.T) {
	configured := map[string]Dot{"one": {ProfileID: "profile-one"}, "two": {ProfileID: "profile-two"}}
	calls := 0
	names := func() map[string]string {
		calls++
		return map[string]string{"one": "Alpha", "two": "Beta"}
	}
	order, err := ResolveSidebarOrder(`["two","one"]`, configured, names)
	if err != nil || calls != 0 || !slices.Equal(order.Handles, []string{"two", "one"}) {
		t.Fatalf("stable handles: %+v, reads=%d, err=%v", order, calls, err)
	}
	byName, err := ResolveSidebarOrder(`["Beta","Alpha"]`, configured, names)
	if err != nil || calls != 1 || !slices.Equal(byName.Handles, order.Handles) {
		t.Fatalf("labels: %+v, reads=%d, err=%v", byName, calls, err)
	}
	if _, err := ResolveSidebarOrder(`["one","Alpha"]`, configured, names); err == nil {
		t.Fatal("same Dot selected twice by handle and display name")
	}
}
