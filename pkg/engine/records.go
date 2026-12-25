package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/destinations"
)

// maxAttempts bounds the attempt counter; callers decide when to give up.
const maxAttempts = 1000

// MarkAttempt records a discovery check of a published theme, and whether
// the check asked Silo to scan it.
func (e *Engine) MarkAttempt(dest destinations.Destination, filename string, scanRequested bool) (Record, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	i := e.find(Record{LibraryID: dest.LibraryID, LocalPath: dest.LocalPath, Filename: filename})
	if i < 0 {
		return Record{}, errors.New("unknown theme")
	}
	r := e.state.Records[i]
	if r.Status != Published {
		return Record{}, errors.New("theme is not awaiting discovery")
	}
	r.Attempts = min(r.Attempts+1, maxAttempts)
	if scanRequested {
		r.ScanRequests = min(r.ScanRequests+1, maxAttempts)
	}
	r.LastAttempt = time.Now().UTC()
	e.state.Records[i] = r
	if err := e.save(); err != nil {
		return Record{}, err
	}
	return r, nil
}

// MarkDiscovered requires the catalog's observed owner and filename-derived
// title. A checksum mismatch protects the file; a failed read does not.
func (e *Engine) MarkDiscovered(dest destinations.Destination, filename, observedOwnerID, observedTitle string) (Record, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return Record{}, errors.New("engine closed")
	}
	i := e.find(Record{LibraryID: dest.LibraryID, LocalPath: dest.LocalPath, Filename: filename})
	if i < 0 {
		return Record{}, errors.New("unknown theme")
	}
	r := e.state.Records[i]
	if r.OwnerID != observedOwnerID || strings.TrimSuffix(filename, filepath.Ext(filename)) != observedTitle {
		return Record{}, errors.New("theme discovery owner or title mismatch")
	}
	if r.Status != Published && r.Status != Discovered {
		return Record{}, errors.New("theme is not awaiting discovery")
	}
	lockCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	owner, unlock, err := lockOwner(lockCtx, r.LocalPath)
	if err != nil {
		return Record{}, err
	}
	defer unlock()
	if err := requireMarker(owner, e.provider, r.OwnerID); err != nil {
		return Record{}, err
	}
	if err := verifyRecord(owner, r); err != nil {
		if !ReadFailed(err) {
			r.Status = Protected
			r.Updated = time.Now().UTC()
			e.state.Records[i] = r
			_ = e.save()
		}
		return Record{}, err
	}
	if r.Status == Discovered {
		return r, nil
	}
	r.Status = Discovered
	r.Attempts = min(r.Attempts+1, maxAttempts)
	r.LastAttempt = time.Now().UTC()
	r.Updated = r.LastAttempt
	e.state.Records[i] = r
	if err := e.save(); err != nil {
		return Record{}, err
	}
	return r, nil
}

// MarkStale freezes an owner's themes. Failed and pending records are left
// out: they may have no file, and restoring them would protect the folder.
func (e *Engine) MarkStale(dest destinations.Destination) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errors.New("engine closed")
	}
	changed := false
	for i, r := range e.state.Records {
		if r.LibraryID == dest.LibraryID && r.LocalPath == dest.LocalPath && r.OwnerID == dest.OwnerID && r.Status != Protected && r.Status != Removing && r.Status != Failed && r.Status != Pending {
			r.Status = Stale
			r.Updated = time.Now().UTC()
			e.state.Records[i] = r
			changed = true
		}
	}
	if !changed {
		return errors.New("no matching managed owner")
	}
	return e.save()
}

// Check verifies all managed files for an owner. Every run uses it, including
// runs that download nothing, so it does not read a theme again while its
// metadata is unchanged. Call SaveStamps after the last check, and
// now and then before it. It returns no records when the owner has none, or
// when its folder was replaced and Check forgot them.
func (e *Engine) Check(ctx context.Context, dest destinations.Destination) ([]Record, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil, errors.New("engine closed")
	}
	hasRecords := false
	at := e.at(dest.LocalPath)
	for _, i := range at {
		r := &e.state.Records[i]
		if r.LibraryID == dest.LibraryID && r.OwnerID == dest.OwnerID && r.Status != Failed {
			hasRecords = true
			break
		}
	}
	if !hasRecords {
		return nil, nil
	}
	owner, unlock, err := lockOwner(ctx, dest.LocalPath)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if forgotten, err := e.forgetReplaced(owner, dest); forgotten || err != nil {
		return nil, err
	}
	if err := requireMarker(owner, e.provider, dest.OwnerID); err != nil {
		return nil, err
	}
	var result []Record
	for _, i := range at {
		r := e.state.Records[i]
		if r.LibraryID != dest.LibraryID || r.OwnerID != dest.OwnerID {
			continue
		}
		if r.Status != Failed && r.Status != Pending && r.Status != Removing {
			verify := e.verifyStamped
			if r.Status == Protected {
				verify = verifyRecord
			}
			if err := verify(owner, r); err != nil {
				return result, e.protect(i, err)
			}
		}
		result = append(result, r)
	}
	return result, nil
}

// forgetReplaced drops an owner's records when its folder holds neither the
// owner marker nor any of their files, and reports whether it did. That is
// what a title deleted with its folder and added again leaves, so there is
// nothing to protect. The caller holds e.mu and the owner lock.
func (e *Engine) forgetReplaced(owner *os.Root, dest destinations.Destination) (bool, error) {
	if _, err := owner.Lstat(ownerMarker); !errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	for _, i := range e.at(dest.LocalPath) {
		r := e.state.Records[i]
		if !ofOwner(r, dest) {
			continue
		}
		if _, err := owner.Lstat(filepath.Join("theme-music", r.Filename)); !errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
	}
	if err := e.forget(dest); err != nil {
		return false, err
	}
	return true, nil
}

// ForgetDeleted drops the records of an owner whose folder was deleted. A
// missing folder can also be on a disk that is not mounted, which the caller
// must rule out first.
func (e *Engine) ForgetDeleted(dest destinations.Destination) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, err := os.Lstat(dest.LocalPath); err == nil {
		return errors.New("owner folder still exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return e.forget(dest)
}

func ofOwner(r Record, dest destinations.Destination) bool {
	return r.LibraryID == dest.LibraryID && r.LocalPath == dest.LocalPath && r.OwnerID == dest.OwnerID
}

// forget drops an owner's records and notes what their files held. The caller holds e.mu.
func (e *Engine) forget(dest destinations.Destination) error {
	old, notes := e.state.Records, e.state.Forgotten
	var gone, left []Record
	for _, r := range old {
		if ofOwner(r, dest) {
			gone = append(gone, r)
		} else {
			left = append(left, r)
		}
	}
	e.rememberForgotten(gone)
	e.state.Records = left
	e.reindex()
	if err := e.save(); err != nil {
		e.state.Records, e.state.Forgotten = old, notes
		e.reindex()
		return err
	}
	return nil
}

// Recover resolves pending intents. A pending file whose content matches
// becomes published; a missing one becomes a retryable failure. A removal
// that was interrupted finishes. A record whose file cannot be read stays as
// it is for the next run, and no failed folder holds up the others. A
// missing folder can be deleted or on a disk that is not mounted, so its
// pending records stay for ForgetDeleted's caller to judge.
func (e *Engine) Recover(ctx context.Context) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return 0, errors.New("engine closed")
	}
	var failures []error
	for i := 0; i < len(e.state.Records); {
		if e.state.Records[i].Status != Removing {
			i++
			continue
		}
		if err := ctx.Err(); err != nil {
			return 0, errors.Join(append(failures, err)...)
		}
		n := len(e.state.Records)
		err := e.finishRemoval(ctx, i)
		if len(e.state.Records) == n {
			// A changed file is now protected; anything else is retried.
			if err != nil && e.state.Records[i].Status == Removing {
				failures = append(failures, err)
			}
			i++
		}
	}
	count := 0
	for i, r := range e.state.Records {
		if r.Status != Pending {
			continue
		}
		if err := ctx.Err(); err != nil {
			return count, errors.Join(append(failures, err)...)
		}
		owner, unlock, err := lockOwner(ctx, r.LocalPath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		err = verifyRecord(owner, r)
		if err == nil {
			err = requireMarker(owner, e.provider, r.OwnerID)
		}
		unlock()
		if ReadFailed(err) {
			failures = append(failures, err)
			continue
		}
		if errors.Is(err, os.ErrNotExist) {
			r.Status = Failed
		} else if err != nil {
			r.Status = Protected
		} else {
			r.Status = Published
			count++
		}
		r.Updated = time.Now().UTC()
		e.state.Records[i] = r
		if saveErr := e.save(); saveErr != nil {
			return count, errors.Join(append(failures, saveErr)...)
		}
	}
	return count, errors.Join(failures...)
}

// Restore returns stale records to published once the caller proves the
// exact destination again. The owner marker and file content must still
// match; otherwise the records become protected. Records whose file cannot be
// read stay stale. Protected records stay protected.
func (e *Engine) Restore(ctx context.Context, owner destinations.Destination) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return 0, errors.New("engine closed")
	}
	count := 0
	var unread error
	for i := range e.state.Records {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		r := e.state.Records[i]
		if r.Status != Stale || r.Destination != owner {
			continue
		}
		locked, unlock, err := lockOwner(ctx, r.LocalPath)
		if err != nil {
			return count, err
		}
		err = requireMarker(locked, e.provider, r.OwnerID)
		if err == nil {
			err = verifyRecord(locked, r)
		}
		unlock()
		if ReadFailed(err) {
			unread = errors.Join(unread, err)
			continue
		}
		r.Updated = time.Now().UTC()
		if err != nil {
			r.Status = Protected
		} else {
			r.Status = Published
			r.Attempts = 0
			r.LastAttempt = time.Time{}
			count++
		}
		e.state.Records[i] = r
		if err := e.save(); err != nil {
			return count, err
		}
	}
	return count, unread
}

// ReadFailed reports whether err is the system failing to read a file or
// folder, for example for lack of memory or because a disk is offline. That
// proves nothing about the content, so the next run checks it again. A path
// that is missing or no longer a folder is a change instead.
func ReadFailed(err error) bool {
	var errno syscall.Errno
	return errors.As(err, &errno) && errno != syscall.ENOENT && errno != syscall.ENOTDIR && errno != syscall.ELOOP
}

// verifyRecord reads a theme in full and compares it with its record.
func verifyRecord(owner *os.Root, r Record) error {
	f, err := openTheme(owner, r)
	if err != nil {
		return err
	}
	defer f.Close()
	return verifyContent(f, r)
}

// openTheme opens a record's file if it still is a regular file of that size.
func openTheme(owner *os.Root, r Record) (*os.File, error) {
	theme, err := owner.OpenRoot("theme-music")
	if err != nil {
		return nil, err
	}
	defer theme.Close()
	info, err := theme.Lstat(r.Filename)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != r.Size {
		return nil, fmt.Errorf("managed theme changed: %s", r.Filename)
	}
	return openFile(theme, r.Filename)
}

func verifyContent(f *os.File, r Record) error {
	hash, n, err := checksumReader(f)
	if ReadFailed(err) {
		return err
	}
	if err != nil || n != r.Size || hash != r.Checksum {
		return errors.New("managed theme checksum changed")
	}
	return nil
}

// Remove deletes a published or discovered theme the engine manages and
// forgets it. A file whose content changed is not deleted: its record
// becomes protected instead. A file that cannot be read stays as it is.
func (e *Engine) Remove(ctx context.Context, rec Record) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errors.New("engine closed")
	}
	i := e.find(rec)
	if i < 0 {
		return errors.New("unknown theme")
	}
	r := e.state.Records[i]
	if r.Status != Published && r.Status != Discovered {
		return errors.New("only a published theme can be removed")
	}
	owner, unlock, err := lockOwner(ctx, r.LocalPath)
	if err != nil {
		return err
	}
	err = requireMarker(owner, e.provider, r.OwnerID)
	if err == nil {
		err = verifyRecord(owner, r)
	}
	unlock()
	if err != nil {
		return e.protect(i, err)
	}
	old := r
	r.Status = Removing
	r.Updated = time.Now().UTC()
	e.state.Records[i] = r
	if err := e.save(); err != nil {
		e.state.Records[i] = old
		return err
	}
	return e.finishRemoval(ctx, i)
}

// finishRemoval deletes the file of the removing record at index i, if its
// content still matches, and drops the record. The caller holds e.mu.
func (e *Engine) finishRemoval(ctx context.Context, i int) error {
	r := e.state.Records[i]
	owner, unlock, err := lockOwner(ctx, r.LocalPath)
	if errors.Is(err, os.ErrNotExist) {
		// The owner folder is gone, and the file with it.
		return e.drop(i)
	}
	if err != nil {
		return err
	}
	defer unlock()
	if err := requireMarker(owner, e.provider, r.OwnerID); err != nil {
		return e.protect(i, err)
	}
	err = verifyRecord(owner, r)
	if errors.Is(err, os.ErrNotExist) {
		return e.drop(i)
	}
	if err != nil {
		return e.protect(i, err)
	}
	theme, err := owner.OpenRoot("theme-music")
	if err != nil {
		return err
	}
	defer theme.Close()
	if err := theme.Remove(r.Filename); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncDir(theme); err != nil {
		return err
	}
	return e.drop(i)
}

func (e *Engine) drop(i int) error {
	old := slices.Clone(e.state.Records)
	e.state.Records = slices.Delete(e.state.Records, i, i+1)
	e.reindex()
	if err := e.save(); err != nil {
		e.state.Records = old
		e.reindex()
		return err
	}
	return nil
}

// protect keeps a file whose owner or content changed and returns why. A
// failed read is only returned.
func (e *Engine) protect(i int, cause error) error {
	if ReadFailed(cause) {
		return cause
	}
	e.state.Records[i].Status = Protected
	e.state.Records[i].Updated = time.Now().UTC()
	if err := e.save(); err != nil {
		return err
	}
	return cause
}
