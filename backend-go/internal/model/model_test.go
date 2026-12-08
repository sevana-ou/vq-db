package model

import "testing"

func TestTurnTakingPartyClass(t *testing.T) {
	cases := []struct {
		p    TurnTakingParty
		want string
	}{
		{TurnTakingParty{}, ClassUnknown},
		{TurnTakingParty{HasScore: true, Score: 0.7}, ClassAgent},
		{TurnTakingParty{HasScore: true, Score: 0.95}, ClassAgent},
		{TurnTakingParty{HasScore: true, Score: 0.3}, ClassHuman},
		{TurnTakingParty{HasScore: true, Score: 0}, ClassHuman},
		{TurnTakingParty{HasScore: true, Score: 0.5}, ClassUncertain},
	}
	for _, c := range cases {
		if got := c.p.Class(); got != c.want {
			t.Errorf("%+v: %s, want %s", c.p, got, c.want)
		}
	}
}
