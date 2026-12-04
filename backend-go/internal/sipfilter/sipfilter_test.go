package sipfilter

import (
	"reflect"
	"testing"
)

func TestMatch(t *testing.T) {
	cases := []struct {
		patterns               []string
		caller, callee, callID string
		want                   bool
	}{
		{nil, "sip:alice@pbx", "", "", false},
		{[]string{"*"}, "", "", "", true},
		{[]string{"alice"}, "sip:ALICE@pbx", "", "", true},
		{[]string{"1001"}, "", "sip:1001@pbx", "", true},
		{[]string{"abc@host"}, "", "", "xyzABC@host", true},
		{[]string{"bob"}, "sip:alice@pbx", "sip:carol@pbx", "id", false},
		{[]string{""}, "sip:alice@pbx", "", "", false},
	}
	for _, c := range cases {
		if got := Match(c.patterns, c.caller, c.callee, c.callID); got != c.want {
			t.Errorf("Match(%v, %q, %q, %q) = %v", c.patterns, c.caller, c.callee, c.callID, got)
		}
	}
}

func TestNormalize(t *testing.T) {
	got := Normalize([]string{" Alice ", "alice", "", "*", "\tBOB\n"})
	if want := []string{"alice", "*", "bob"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Normalize = %v, want %v", got, want)
	}
}
