// Package engine durably publishes validated theme audio and tracks each
// published file until Silo lists it. It requires a fresh destination proof
// from the caller.
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/crowquillx/silo-theme-songs/pkg/destinations"
)

const protocol = 1
const maxAudioBytes int64 = 512 << 20
const maxRecords = 10000
const maxStateBytes = 16 << 20

type Status string

const (
	Pending    Status = "pending"
	Published  Status = "published"
	Discovered Status = "discovered"
	Protected  Status = "protected"
	Stale      Status = "stale"
	Failed     Status = "failed"
	// Removing marks a theme Remove is deleting. Recover finishes the job.
	Removing Status = "removing"
)

type Record struct {
	Destination destinations.Destination `json:"destination"`
	Provider    string                   `json:"provider"`
	LibraryID   string                   `json:"library_id"`
	OwnerID     string                   `json:"owner_id"`
	LocalPath   string                   `json:"local_path"`
	ServerPath  string                   `json:"server_path"`
	Fingerprint string                   `json:"fingerprint"`
	SourceID    string                   `json:"source_id"`
	// Audio names the processing the file received, such as the loudness
	// target. Empty, as in records from before loudness settings, means the
	// source's own level.
	Audio string `json:"audio,omitempty"`
	// Releveled marks a theme made from the one saved before it, not from its
	// source. Versions without this field ignore it and drop it when they save.
	Releveled bool `json:"releveled,omitempty"`

	Filename string `json:"filename"`
	Checksum string `json:"checksum"`
	Size     int64  `json:"size"`
	Status   Status `json:"status"`
	// Attempts counts discovery checks; LastAttempt is the latest one.
	// ScanRequests counts the checks that also asked Silo to scan the file.
	Attempts     int       `json:"attempts"`
	LastAttempt  time.Time `json:"last_attempt"`
	ScanRequests int       `json:"scan_requests,omitempty"`
	Updated      time.Time `json:"updated"`
}

// state is saved as state.json. Versions before 0.2.0 also saved an Autoscan
// journal there; Open ignores it and the next save drops it.
type state struct {
	Version int      `json:"version"`
	Records []Record `json:"records"`
}

type Engine struct {
	mu       sync.Mutex
	root     *os.Root
	lock     *os.File
	provider string
	state    state
	closed   bool
	// byPath and byItem hold the positions in state.Records of the records
	// for a local path and for an item, in order. They are nil until needed.
	// Whatever adds, drops or replaces a record calls reindex. A change of
	// status does not need it.
	byPath, byItem map[string][]int

	// stamps are keyed by stampKey; stampsChanged marks unsaved ones.
	stamps        map[string]stamp
	stampsChanged bool
	// now is replaced in tests.
	now func() time.Time
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,159}\.(mp3|m4a|m4b|flac|ogg|opus|wav|aac)$`)
var providerPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)
var sourcePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:._-]{0,199}$`)
var audioPattern = regexp.MustCompile(`^([a-z][a-z0-9:._-]{0,63})?$`)

func Open(stateDir, provider string) (*Engine, error) {
	if !providerPattern.MatchString(provider) {
		return nil, errors.New("invalid provider name")
	}
	if !filepath.IsAbs(stateDir) || filepath.Clean(stateDir) != stateDir {
		return nil, errors.New("state directory must be normalized and absolute")
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(stateDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("invalid state directory")
	}
	root, err := os.OpenRoot(stateDir)
	if err != nil {
		return nil, err
	}
	lock, err := root.OpenFile(".silo-theme-state.lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		root.Close()
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		root.Close()
		return nil, errors.New("state already open by another process")
	}
	e := &Engine{root: root, lock: lock, provider: provider, stamps: loadStamps(root), now: time.Now}
	f, err := root.OpenFile("state.json", os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		e.state = state{Version: protocol}
		return e, nil
	}
	if err != nil {
		e.Close()
		return nil, err
	}
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxStateBytes {
		f.Close()
		e.Close()
		return nil, errors.New("invalid engine state")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxStateBytes+1))
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		e.Close()
		return nil, err
	}
	if len(data) > maxStateBytes || json.Unmarshal(data, &e.state) != nil || e.state.Version != protocol || len(e.state.Records) > maxRecords {
		e.Close()
		return nil, errors.New("invalid engine state")
	}
	return e, nil
}

func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	e.closed = true
	_ = syscall.Flock(int(e.lock.Fd()), syscall.LOCK_UN)
	lockErr := e.lock.Close()
	rootErr := e.root.Close()
	if lockErr != nil {
		return lockErr
	}
	return rootErr
}

func (e *Engine) save() error {
	if e.closed {
		return errors.New("engine closed")
	}
	data, err := json.Marshal(e.state)
	if err != nil {
		return err
	}
	if len(data) > maxStateBytes {
		return errors.New("engine state full")
	}
	return e.write("state.json", data)
}

// write replaces a file in the state directory.
func (e *Engine) write(file string, data []byte) error {
	name := fmt.Sprintf(".state-%d.tmp", time.Now().UnixNano())
	f, err := e.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer e.root.Remove(name)
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := e.root.Rename(name, file); err != nil {
		return err
	}
	return syncDir(e.root)
}

func syncDir(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (e *Engine) Records() []Record {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Record(nil), e.state.Records...)
}

func recordKey(r Record) string { return r.LibraryID + "\x00" + r.LocalPath + "\x00" + r.Filename }

// find returns the position of the record for the same file as r, or -1.
func (e *Engine) find(r Record) int {
	key := recordKey(r)
	for _, i := range e.at(r.LocalPath) {
		if recordKey(e.state.Records[i]) == key {
			return i
		}
	}
	return -1
}

// at returns the positions of a local path's records, in order. The caller
// holds e.mu.
func (e *Engine) at(path string) []int {
	e.index()
	return e.byPath[path]
}

func (e *Engine) index() {
	if e.byPath != nil {
		return
	}
	n := len(e.state.Records)
	e.byPath, e.byItem = make(map[string][]int, n), make(map[string][]int, n)
	for i := range e.state.Records {
		r := &e.state.Records[i]
		e.byPath[r.LocalPath] = append(e.byPath[r.LocalPath], i)
		e.byItem[r.Destination.ItemID] = append(e.byItem[r.Destination.ItemID], i)
	}
}

// reindex makes the next lookup index the records again.
func (e *Engine) reindex() { e.byPath, e.byItem = nil, nil }

// RecordsAt returns the records Records would, for one local path only.
func (e *Engine) RecordsAt(path string) []Record {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Record
	for _, i := range e.at(path) {
		out = append(out, e.state.Records[i])
	}
	return out
}

// Manages reports whether an item has a record that did not fail.
func (e *Engine) Manages(itemID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.index()
	for _, i := range e.byItem[itemID] {
		if e.state.Records[i].Status != Failed {
			return true
		}
	}
	return false
}

func checksumFile(path string) (string, int64, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxAudioBytes {
		return "", 0, errors.New("staged audio must be a bounded regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxAudioBytes+1))
	if err != nil || n != info.Size() {
		return "", 0, errors.New("staged audio changed")
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func checksumReader(r io.Reader) (string, int64, error) {
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(r, maxAudioBytes+1))
	if err != nil || n > maxAudioBytes {
		return "", n, errors.New("audio checksum failed")
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func validDestination(d destinations.Destination) error {
	if d.LibraryID == "" || d.OwnerID == "" || d.ServerPath == "" || d.LocalPath == "" || d.Fingerprint == "" {
		return errors.New("incomplete destination proof")
	}
	if len(d.LocalPath) > 4096 || len(d.ServerPath) > 4096 || !filepath.IsAbs(d.LocalPath) || filepath.Clean(d.LocalPath) != d.LocalPath || !filepath.IsAbs(d.ServerPath) || filepath.Clean(d.ServerPath) != d.ServerPath {
		return errors.New("invalid destination path")
	}
	return destinations.CheckLocal(d.LocalPath)
}

func validFilename(name string) bool {
	return namePattern.MatchString(name) && !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "theme.")
}

func (e *Engine) Publish(ctx context.Context, dest destinations.Destination, sourceID, filename, stagedPath string, revalidate func(context.Context) error) (Record, error) {
	return e.PublishAudio(ctx, dest, sourceID, "", filename, stagedPath, revalidate)
}

// PublishAudio publishes like Publish and records the audio processing the
// staged file received.
func (e *Engine) PublishAudio(ctx context.Context, dest destinations.Destination, sourceID, audio, filename, stagedPath string, revalidate func(context.Context) error) (Record, error) {
	return e.publish(ctx, dest, sourceID, audio, false, filename, stagedPath, revalidate)
}

// PublishReleveled publishes like PublishAudio and records that the file was
// made from a saved theme.
func (e *Engine) PublishReleveled(ctx context.Context, dest destinations.Destination, sourceID, audio, filename, stagedPath string, revalidate func(context.Context) error) (Record, error) {
	return e.publish(ctx, dest, sourceID, audio, true, filename, stagedPath, revalidate)
}

func (e *Engine) publish(ctx context.Context, dest destinations.Destination, sourceID, audio string, releveled bool, filename, stagedPath string, revalidate func(context.Context) error) (Record, error) {
	if err := validDestination(dest); err != nil {
		return Record{}, err
	}
	if !validFilename(filename) || !sourcePattern.MatchString(sourceID) || !audioPattern.MatchString(audio) || revalidate == nil {
		return Record{}, errors.New("invalid publication request")
	}
	checksum, size, err := checksumFile(stagedPath)
	if err != nil {
		return Record{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return Record{}, errors.New("engine closed")
	}
	owner, unlock, err := lockOwner(ctx, dest.LocalPath)
	if err != nil {
		return Record{}, err
	}
	defer unlock()
	if err := checkMarker(owner, e.provider, dest.OwnerID); err != nil {
		return Record{}, err
	}
	if err := revalidate(ctx); err != nil {
		return Record{}, err
	}
	if err := validDestination(dest); err != nil {
		return Record{}, err
	}
	if err := ctx.Err(); err != nil {
		return Record{}, err
	}
	replaceIndex := -1
	if i := e.find(Record{LibraryID: dest.LibraryID, LocalPath: dest.LocalPath, Filename: filename}); i >= 0 {
		r := e.state.Records[i]
		if r.Status == Failed {
			replaceIndex = i
		} else if r.SourceID != sourceID || r.Audio != audio || r.Checksum != checksum || r.Fingerprint != dest.Fingerprint || r.Status == Protected || r.Status == Stale {
			return Record{}, errors.New("existing managed file differs; operator review required")
		} else if r.Status == Published || r.Status == Discovered {
			if err := requireMarker(owner, e.provider, dest.OwnerID); err != nil {
				return Record{}, err
			}
			if err := verifyRecord(owner, r); err != nil {
				r.Status = Protected
				e.state.Records[i] = r
				_ = e.save()
				return Record{}, err
			}
			return r, nil
		} else {
			return Record{}, errors.New("pending publication requires recovery")
		}
	}
	if replaceIndex < 0 && len(e.state.Records) >= maxRecords {
		return Record{}, errors.New("engine state full")
	}
	owned := map[string]Record{}
	if len(e.state.Records) > 0 {
		for _, r := range e.state.Records {
			if r.LocalPath == dest.LocalPath && r.Status != Failed {
				if err := requireMarker(owner, e.provider, dest.OwnerID); err != nil {
					return Record{}, err
				}
				break
			}
		}
	}
	for i, r := range e.state.Records {
		if r.LocalPath != dest.LocalPath {
			continue
		}
		if r.OwnerID != dest.OwnerID || r.LibraryID != dest.LibraryID {
			return Record{}, errors.New("owner claimed by another catalog item")
		}
		switch r.Status {
		case Discovered:
			if err := verifyRecord(owner, r); err != nil {
				r.Status = Protected
				e.state.Records[i] = r
				_ = e.save()
				return Record{}, err
			}
			owned[r.Filename] = r
		case Failed:
		default:
			return Record{}, errors.New("owner has an unconfirmed or protected theme")
		}
	}
	theme, err := themeRoot(owner)
	if err != nil {
		return Record{}, err
	}
	defer theme.Close()
	if err := checkUnownedAudio(owner, theme, owned); err != nil {
		return Record{}, err
	}
	r := Record{Destination: dest, Provider: e.provider, LibraryID: dest.LibraryID, OwnerID: dest.OwnerID, LocalPath: dest.LocalPath, ServerPath: dest.ServerPath, Fingerprint: dest.Fingerprint, SourceID: sourceID, Audio: audio, Releveled: releveled, Filename: filename, Checksum: checksum, Size: size, Status: Pending, Updated: time.Now().UTC()}
	var old Record
	if replaceIndex >= 0 {
		old = e.state.Records[replaceIndex]
		e.state.Records[replaceIndex] = r
	} else {
		e.state.Records = append(e.state.Records, r)
	}
	e.reindex()
	if err := e.save(); err != nil {
		if replaceIndex >= 0 {
			e.state.Records[replaceIndex] = old
		} else {
			e.state.Records = e.state.Records[:len(e.state.Records)-1]
		}
		e.reindex()
		return Record{}, err
	}
	if err := writeMarker(owner, e.provider, dest.OwnerID); err != nil {
		return Record{}, err
	}
	if err := copyAndLink(ctx, theme, filename, stagedPath, checksum, size); err != nil {
		return Record{}, err
	}
	if err := syncDir(theme); err != nil {
		return Record{}, err
	}
	i := e.find(r)
	r.Status = Published
	r.Updated = time.Now().UTC()
	e.state.Records[i] = r
	if err := e.save(); err != nil {
		e.state.Records[i].Status = Pending
		return Record{}, err
	}
	return r, nil
}
