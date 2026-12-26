package bash

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"sync/atomic"
)

// OutputFiles keeps the whole output of commands whose excerpt leaves something out, in numbered files in one folder of the run, so the model can read the rest without running the command again. The commands of a run share it, also when they run at the same time. A nil OutputFiles keeps nothing, and no failure here ever changes the outcome of a command.
type OutputFiles struct {
	// root confines every file to the folder that was opened when the run started, even when a command without the sandbox replaces the folder later.
	root *os.Root
	// folder is the path that commands get, which the shell must be able to use without quotes.
	folder string
	// limit bounds the bytes of all files together, and used counts them.
	limit int64
	used  atomic.Int64
	last  atomic.Int64
}

// OutputVariable names the environment variable that holds the folder. A result names a file through it, because the variable is short and reads the same in every run.
const OutputVariable = "UIO_OUTPUT"

// NewOutputFiles opens an existing folder for at most limit bytes of output. The caller closes it once every command has ended.
func NewOutputFiles(folder string, limit int64) (*OutputFiles, error) {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return nil, err
	}
	return &OutputFiles{root: root, folder: folder, limit: limit}, nil
}

// Close closes the folder. The files stay until the caller removes them.
func (files *OutputFiles) Close() error {
	if files == nil {
		return nil
	}
	return files.root.Close()
}

// Folder is the path that commands get in OutputVariable, or empty when nothing is kept.
func (files *OutputFiles) Folder() string {
	if files == nil {
		return ""
	}
	return files.folder
}

// create starts the next file, or returns nil when it cannot. The exclusive mode refuses a name that exists, and with it a link that a command placed there, so uio never writes to a file it did not make.
func (files *OutputFiles) create() *outputFile {
	if files == nil {
		return nil
	}
	for range outputFileAttempts {
		name := strconv.FormatInt(files.last.Add(1), 10) + ".txt"
		file, err := files.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			return &outputFile{files: files, file: file, name: name}
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil
		}
	}
	return nil
}

// outputFileAttempts bounds how many taken names create passes over. Only a command without the sandbox can take one.
const outputFileAttempts = 100

// outputFile is one output on its way to a file. A nil outputFile takes every call and keeps nothing.
type outputFile struct {
	files *OutputFiles
	file  *os.File
	name  string
	size  int64
	// closed is set once the file was kept or discarded, after which writes are dropped.
	closed bool
}

// write adds data. A file that fails, or that no longer fits the limit of the run, is discarded, because a file that silently lacks a part would mislead the model.
func (output *outputFile) write(data []byte) {
	if output == nil || output.closed {
		return
	}
	size := int64(len(data))
	output.size += size
	if output.files.used.Add(size) > output.files.limit {
		output.discard()
		return
	}
	if _, err := output.file.Write(data); err != nil {
		output.discard()
	}
}

// keep closes the file and returns the text that names it for the model, or an empty string when the output is not whole on disk.
func (output *outputFile) keep() string {
	if output == nil || output.closed {
		return ""
	}
	if output.file.Close() != nil {
		output.discard()
		return ""
	}
	output.closed = true
	return "$" + OutputVariable + "/" + output.name
}

// discard removes the file and gives its bytes back to the limit of the run. It does nothing for a file that was kept or discarded before.
func (output *outputFile) discard() {
	if output == nil || output.closed {
		return
	}
	output.closed = true
	// The file is not needed any more, and the folder goes when the run ends, so a failure here changes nothing.
	_ = output.file.Close()
	_ = output.files.root.Remove(output.name)
	output.files.used.Add(-output.size)
}
