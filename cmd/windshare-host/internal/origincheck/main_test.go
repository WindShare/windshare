package main

import (
	"bytes"
	"testing"
)

func TestRunValidatesAndCanonicalizesOrigins(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"https://donate.ourworld.top", "https://donate.ourworld.top"},
		{"HTTPS://DONATE.ourworld.top:443/", "https://donate.ourworld.top"},
		{"https://[::1]:8443/", "https://[::1]:8443"},
		{"https://例子.测试/", "https://xn--fsqu00a.xn--0zwm56d"},
	} {
		var stdout bytes.Buffer
		if err := run([]string{tc.raw}, &stdout); err != nil {
			t.Fatalf("run(%q) error = %v", tc.raw, err)
		}
		if stdout.String() != tc.want {
			t.Fatalf("run(%q) stdout = %q, want %q", tc.raw, stdout.String(), tc.want)
		}
	}
}

func TestRunRejectsInvalidOriginsAndArity(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"https://donate.ourworld.top", "extra"},
		{"https://donate.ourworld.top/v1/supershare/redeem"},
		{"http://127.0.0.1:8787"},
		{"donate.ourworld.top"},
		{"-h"},
	} {
		var stdout bytes.Buffer
		if err := run(args, &stdout); err == nil {
			t.Fatalf("run(%q) unexpectedly succeeded with stdout=%q", args, stdout.String())
		}
		if stdout.Len() != 0 {
			t.Fatalf("run(%q) wrote stdout on failure: %q", args, stdout.String())
		}
	}
}
