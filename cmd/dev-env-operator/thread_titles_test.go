package main

import "testing"

func TestThreadTitlesFlag(t *testing.T) {
	o, err := parseFlags(nil)
	if err != nil || o.threadTitles {
		t.Fatalf("thread titles should default off: enabled=%t, error=%v", o.threadTitles, err)
	}
	o, err = parseFlags([]string{"--enable-thread-titles"})
	if err != nil || !o.threadTitles {
		t.Fatalf("thread titles should enable on request: enabled=%t, error=%v", o.threadTitles, err)
	}
}
