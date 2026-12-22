package main

import "testing"

// TestTableColumns protects the column rule: cells split where every row has a gap, an empty cell stays an empty field so later values keep their column, and lines that are not part of a table are left alone.
func TestTableColumns(t *testing.T) {
	input := "before text\nNAME     STATUS    PORTS     AGE\nweb      Up 2m               5m\ncache    Exited    6379/tcp  1h\nworker   Up 1m               2m\nafter text\n"
	want := "before text\nNAME\tSTATUS\tPORTS\tAGE\nweb\tUp 2m\t\t5m\ncache\tExited\t6379/tcp\t1h\nworker\tUp 1m\t\t2m\nafter text\n"
	if got := tableColumns(input); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	// Two padded lines are not a table.
	if input := "a  b\nc  d\n"; tableColumns(input) != input {
		t.Fatal("a two-line block was rewritten")
	}
}

// TestLayerProgress protects that only completed layers lose their intermediate lines; a layer that failed keeps all of them.
func TestLayerProgress(t *testing.T) {
	input := "tag: Pulling from library/redis\n6e771e15690e: Pulling fs layer\n080f8dfc707b: Pulling fs layer\n6e771e15690e: Download complete\n6e771e15690e: Pull complete\n080f8dfc707b: Waiting\nerror pulling image\n"
	want := "tag: Pulling from library/redis\n080f8dfc707b: Pulling fs layer\n6e771e15690e: Pull complete\n080f8dfc707b: Waiting\nerror pulling image\n"
	if got := layerProgress(input); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}

// TestJSONStream protects that only a run of several JSON values is compacted, one per line, and that other text, including a single value and text that only starts with JSON, stays as it is.
func TestJSONStream(t *testing.T) {
	if got := jsonStream("{\n\t\"a\": 1\n}\n{\n\t\"b\": [1, 2]\n}\n"); got != "{\"a\":1}\n{\"b\":[1,2]}\n" {
		t.Fatalf("got %q", got)
	}
	for _, unchanged := range []string{"{\n\t\"a\": 1\n}\n", "{\"a\": 1}\nnot json\n", "plain text\n"} {
		if got := jsonStream(unchanged); got != unchanged {
			t.Fatalf("%q became %q", unchanged, got)
		}
	}
}

// TestIdenticalLines protects that only runs of three or more identical lines fold, and that the count says how many were removed.
func TestIdenticalLines(t *testing.T) {
	input := "a\na\nb\nb\nb\nb\nc\n"
	want := "a\na\nb\n[repeated 3 more times]\nc\n"
	if got := identicalLines(input); got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
}
