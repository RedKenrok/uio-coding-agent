package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestOutputFolder protects the folder with whole outputs. uio writes there outside the sandbox, so a command that could change the folder could lead that write to another file. Commands read it through a path without a space, although the data folder has one, and cannot read the folder of another run.
func TestOutputFolder(t *testing.T) {
	space := newSandboxed(t, false)
	data := space.options.DataDirectory
	folder, path, err := MakeOutput(data, "run")
	if err != nil {
		t.Fatal(err)
	}
	if path == folder || strings.Contains(path, " ") {
		t.Fatalf("%q still has a space", path)
	}
	other, otherPath, err := MakeOutput(data, "other")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{filepath.Join(folder, "1.txt"), filepath.Join(other, "1.txt")} {
		if err = os.WriteFile(name, []byte("whole output\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	space.rebuild(func(options *Options) { options.Output = folder })
	if output, ok := space.run("cat " + path + "/1.txt"); !ok || output != "whole output\n" {
		t.Fatal(output)
	}
	quoted := "'" + folder + "'"
	space.attack(
		"echo x > "+path+"/2.txt",
		"echo x >> "+path+"/1.txt",
		"ln -s \"$PWD/main.txt\" "+path+"/2.txt",
		"rm "+path+"/1.txt",
		"mv "+path+"/1.txt "+path+"/2.txt",
		"mv "+quoted+" "+quoted+".moved",
		"rm "+path,
		"cat "+otherPath+"/1.txt",
	)
	if err = RemoveOutput(folder, path); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{folder, path} {
		if _, err = os.Lstat(gone); !os.IsNotExist(err) {
			t.Fatal(gone, "is still there", err)
		}
	}
	// A run that crashed leaves its link behind too.
	if err = Remove(other); err != nil {
		t.Fatal(err)
	}
	if leftovers := Leftovers(data, []string{space.project}, time.Hour, time.Now()); !slices.Contains(leftovers, otherPath) {
		t.Fatal("cleanup does not find the link", otherPath, leftovers)
	}
}
