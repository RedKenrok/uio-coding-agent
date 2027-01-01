package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// TestReadWriteTrace protects the counts of disk writes: lines of several processes add up per kind of file, names that change between invocations count as one kind, and a path outside the benchmark folder stays visible.
func TestReadWriteTrace(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "trace")
	lines := "1\t10\twrite\t4096\t" + root + "/data/uio.db-wal\n" +
		"2\t11\twrite\t24\t" + root + "/data/uio.db-wal\n" +
		"1\t11\tcommit\t0\t" + root + "/data/uio.db-wal\n" +
		"1\t12\tfsync\t0\t" + root + "/data/uio.db-wal\n" +
		"1\t13\tfullfsync\t0\t" + root + "/data/models.json\n" +
		"1\t14\tcreate\t0\t" + root + "/data/output/3ey7ryv1yv9nw5b9fmxndyme8w/1.txt\n" +
		"1\t15\tunlink\t0\t" + root + "/data/output/y0by2gz7sp9d03nffey2n64k8w/1.txt\n" +
		"1\t16\tcreate\t0\t" + root + "/data/snapshots/store.git/objects/ab/cdef\n" +
		"1\t16\tcreate\t0\t" + root + "/data/sandbox/0123456789abcdef/snapshots/objects/tmp_objdir-transaction-dPq7uj/pack\n" +
		"1\t17\tmkdir\t0\t/elsewhere\n"
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readWriteTrace(path, root)
	want := []diskWrites{
		{File: "data/uio.db-wal", Writes: 2, Bytes: 4120, Commits: 1, Flushes: 1},
		{File: "/elsewhere", Changes: 1},
		{File: "data/models.json", DriveFlushes: 1},
		{File: "data/output/*/1.txt", Changes: 2},
		{File: "data/sandbox/*/snapshots/objects/tmp_objdir-transaction-*/pack", Changes: 1},
		{File: "data/snapshots/store.git/objects/*", Changes: 1},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v", got, err)
	}
	if err = os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err = readWriteTrace(path, root); err != nil || len(got) != 0 {
		t.Fatalf("an empty trace gave %+v, %v", got, err)
	}
}
