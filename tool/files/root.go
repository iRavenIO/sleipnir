// Package files holds the tools that read and write files beneath one folder.
//
// The folder is opened once. Each path is resolved beneath it name by name when it is used, and what is opened is
// compared with what was looked at. So a link, a .. or a file that is swapped in between leads to an error and never out
// of the folder, nor around a rule about paths.
package files

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"

	"github.com/iRavenIO/sleipnir/policy"
	"github.com/iRavenIO/sleipnir/tool"
)

var (
	errOutside = errors.New("the path leads out of the folder of the run")
	errMoved   = errors.New("the file was swapped for another one while it was opened")
	errNoFile  = errors.New("there is no plain file at this path")
	errNoDir   = errors.New("there is no folder at this path")
	errLong    = errors.New("the file is larger than 16 MiB")
)

const (
	maxFile  = 16 << 20
	maxLinks = 40
	// ownPrefix begins the names of files that are not finished yet.
	ownPrefix = ".sleipnir-"
)

// Root is the folder of a run, and beside it folders that the run can only read.
type Root struct {
	root  *os.Root
	extra map[string]*os.Root
}

// Open opens the folder of a run. extra names further folders that the run can read: one with the name docs has the path
// @docs.
func Open(dir string, extra map[string]string) (*Root, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	r := &Root{root: root, extra: map[string]*os.Root{}}
	for name, dir := range extra {
		if name == "" || strings.ContainsAny(name, "/\\\x00") {
			_ = r.Close()
			return nil, fmt.Errorf("files: %q cannot be the name of a folder", name)
		}
		if r.extra[name], err = os.OpenRoot(dir); err != nil {
			delete(r.extra, name)
			_ = r.Close()
			return nil, err
		}
	}
	return r, nil
}

// Close gives the folders back.
func (r *Root) Close() error {
	errs := []error{r.root.Close()}
	for _, e := range r.extra {
		errs = append(errs, e.Close())
	}
	return errors.Join(errs...)
}

// place is where a path leads to once its links are followed.
type place struct {
	root  *os.Root
	label string   // @name of a further folder, or nothing
	names []string // from the root, without a link and without ..
}

// path is the path that rules are compared with and that the model reads.
func (p place) path() string {
	at := strings.Join(p.names, "/")
	switch {
	case p.label != "":
		return path.Join(p.label, at)
	case at == "":
		return "."
	}
	return at
}

// find follows a path. What does not exist is no error, because it may be about to be written.
func (r *Root) find(at string) (place, error) {
	p := place{root: r.root}
	if strings.ContainsRune(at, 0) {
		return p, errors.New("a path cannot hold a null byte")
	}
	if strings.HasPrefix(at, "/") || os.PathSeparator != '/' && strings.ContainsAny(at, `\:`) {
		return p, errOutside
	}
	if first, rest, _ := strings.Cut(at, "/"); strings.HasPrefix(first, "@") {
		if root := r.extra[first[1:]]; root != nil {
			p.root, p.label, at = root, first, rest
		}
	}
	todo := strings.Split(at, "/")
	for links := 0; len(todo) > 0; {
		name := todo[0]
		todo = todo[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			if len(p.names) == 0 {
				return p, errOutside
			}
			p.names = p.names[:len(p.names)-1]
			continue
		}
		here := strings.Join(append(p.names[:len(p.names):len(p.names)], name), "/")
		info, err := p.root.Lstat(here)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			p.names = append(p.names, name)
			for _, rest := range todo {
				if rest == ".." {
					return p, fs.ErrNotExist
				}
				if rest != "" && rest != "." {
					p.names = append(p.names, rest)
				}
			}
			return p, nil
		case err != nil:
			return p, err
		case info.Mode()&fs.ModeSymlink == 0:
			p.names = append(p.names, name)
			continue
		}
		if links++; links > maxLinks {
			return p, errors.New("the path has too many links")
		}
		to, err := p.root.Readlink(here)
		if err != nil {
			return p, err
		}
		if strings.HasPrefix(to, "/") || os.PathSeparator != '/' && strings.ContainsAny(to, `\:`) {
			return p, errOutside
		}
		todo = append(strings.Split(to, "/"), todo...)
	}
	return p, nil
}

// openDir opens a folder name by name. Each one is a folder and no link at the moment when it is opened, and from then
// on it stays that folder, whatever becomes of its name. With create, a folder that is missing is made.
func openDir(root *os.Root, names []string, create bool) (*os.Root, error) {
	dir, err := root.OpenRoot(".")
	for _, name := range names {
		if err != nil {
			return nil, err
		}
		if create {
			if err = dir.Mkdir(name, 0o755); errors.Is(err, fs.ErrExist) {
				err = nil
			}
		}
		var next *os.Root
		if err == nil {
			next, err = openChild(dir, name)
		}
		_ = dir.Close()
		dir = next
	}
	return dir, err
}

func openChild(dir *os.Root, name string) (*os.Root, error) {
	info, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errNoDir
	}
	child, err := dir.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if now, err := child.Stat("."); err != nil || !os.SameFile(info, now) {
		_ = child.Close()
		return nil, errMoved
	}
	return child, nil
}

// readFile reads a plain file of a folder that is open.
func readFile(dir *os.Root, name string, most int64) ([]byte, fs.FileMode, error) {
	info, err := dir.Lstat(name)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, errNoFile
	}
	if info.Size() > most {
		return nil, 0, errLong
	}
	// Without waiting, in case a pipe has taken the place of the file.
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = f.Close() }()
	if now, err := f.Stat(); err != nil || !os.SameFile(info, now) {
		return nil, 0, errMoved
	}
	data, err := io.ReadAll(io.LimitReader(f, most+1))
	if err == nil && int64(len(data)) > most {
		err = errLong
	}
	return data, info.Mode().Perm(), err
}

// read gives the file at a place.
func (p place) read() ([]byte, fs.FileMode, error) {
	if len(p.names) == 0 {
		return nil, 0, errNoFile
	}
	dir, err := openDir(p.root, p.names[:len(p.names)-1], false)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = dir.Close() }()
	return readFile(dir, p.names[len(p.names)-1], maxFile)
}

// write puts a file in the place of the old one in one step. Until then the old one is whole. own is a name that no
// other write has; one that a crash left behind under it is taken away.
func (p place) write(data []byte, mode fs.FileMode, own string) error {
	dir, err := openDir(p.root, p.names[:len(p.names)-1], true)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	temp := ownPrefix + digest([]byte(own))[:16]
	if err := dir.Remove(temp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := dir.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err == nil {
		err = dir.Rename(temp, p.names[len(p.names)-1])
	}
	if err != nil {
		_ = dir.Remove(temp)
		return err
	}
	syncDir(dir)
	return nil
}

func (p place) remove() error {
	dir, err := openDir(p.root, p.names[:len(p.names)-1], false)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	err = dir.Remove(p.names[len(p.names)-1])
	syncDir(dir)
	return err
}

// syncDir makes a new name last. Not every system can do it, and the file itself is kept already.
func syncDir(dir *os.Root) {
	if f, err := dir.Open("."); err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// at follows the path of a call and asks the rules about the place where it leads to.
func (r *Root) at(path string, rules policy.Paths, write bool) (place, error) {
	p, err := r.find(path)
	if err != nil {
		return p, failed(err)
	}
	if !rules.MayRead(p.path()) || write && (p.label != "" || !rules.MayWrite(p.path())) {
		return p, &tool.Denied{Text: fmt.Sprintf("A rule does not allow this for the path %q.", p.path())}
	}
	return p, nil
}

// failed gives the model the reason of an error. Nothing was changed.
func failed(err error) error {
	text := err.Error()
	var at *fs.PathError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		text = "there is nothing at this path"
	case errors.As(err, &at):
		text = at.Err.Error()
	}
	return &tool.Failed{Text: "It did not work: " + text + "."}
}
