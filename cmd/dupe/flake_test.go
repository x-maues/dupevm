package main

import "testing"

func TestFailureLine(t *testing.T) {
	unittest := `F
======================================================================
FAIL: test_order_total (test_checkout.TestCheckout.test_order_total)
----------------------------------------------------------------------
Traceback (most recent call last):
  File "/work/test_checkout.py", line 39, in test_order_total
AssertionError: 191979 != 172782 : order total mismatch

----------------------------------------------------------------------
Ran 1 test in 0.051s

FAILED (failures=1)
`
	cases := []struct {
		stderr, stdout, want string
	}{
		{unittest, "", "AssertionError: 191979 != 172782 : order total mismatch"},
		{"", "all good\nexit status 3\n", "exit status 3"},
		{"", "", ""},
		{"  \n\n", "fell over\n", "fell over"},
	}
	for _, c := range cases {
		if got := failureLine(c.stderr, c.stdout); got != c.want {
			t.Errorf("failureLine(%q, %q) = %q, want %q", c.stderr, c.stdout, got, c.want)
		}
	}
}

func TestTally(t *testing.T) {
	rs := []flakeResult{{Outcome: "pass"}, {Outcome: "fail"}, {Outcome: "timeout"}, {Outcome: "error"}, {Outcome: "pass"}}
	p, f, to, e := tally(rs)
	if p != 2 || f != 2 || to != 1 || e != 1 {
		t.Errorf("tally = %d %d %d %d, want 2 2 1 1", p, f, to, e)
	}
}
