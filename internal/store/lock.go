package store

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/grunclepug/rig/flock"
)

// ErrInUse reports a database that another sift process has open.
var ErrInUse = errors.New("another sift has this library open")

// Lock claims the database at path for this process until the lock is closed.
// It returns an error wrapping ErrInUse when another process holds it.
func Lock(path string) (*flock.Lock, error) {
	dsn, err := databaseURL(path)
	if err != nil {
		return nil, err
	}
	file := dsn.Path
	if file == "" {
		if file, err = url.PathUnescape(dsn.Opaque); err != nil {
			return nil, fmt.Errorf("decode sqlite URI path: %w", err)
		}
	}
	// One database has one lock, whatever link it is opened through.
	file = followLinks(file)
	lock, err := flock.Acquire(file + ".lock")
	if errors.Is(err, flock.ErrBusy) {
		return nil, fmt.Errorf("%w (%s)", ErrInUse, file)
	}
	if err != nil {
		return nil, fmt.Errorf("lock library: %w", err)
	}
	return lock, nil
}

// followLinks returns the file that opening path reads or creates. Unlike
// filepath.EvalSymlinks it also follows a link to a file that doesn't exist yet.
func followLinks(path string) string {
	const maxLinks = 40 // as many as Linux follows
	for range maxLinks {
		target, err := os.Readlink(path)
		if err != nil {
			break
		}
		if !filepath.IsAbs(target) {
			// Joining would drop "..", which is wrong behind a linked folder.
			dir, _ := filepath.Split(path)
			target = dir + target
		}
		path = target
	}
	return path
}
