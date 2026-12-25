package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"strconv"
	"syscall"
	"time"
)

// Stamps let Check skip reading a theme whose metadata has not changed since
// it was last read in full. They live beside state.json, not in it: losing
// them only costs another read, they cannot fill the state, and versions
// without them read the same state.
const stampsFile = "stamps.json"

const (
	// A theme is read in full again after 23 to 30 days, spread by path, to
	// find what the metadata misses: bit rot, and edits on file systems whose
	// ctime is not a change time, such as FAT.
	rereadAfter  = 23 * 24 * time.Hour
	rereadSpread = 7 * 24 * time.Hour
	// A file changed this recently could change again within the same
	// timestamp, so its metadata proves nothing yet.
	stampSettles = 10 * time.Second
)

// stamp is a file's metadata when its content last matched its record. Any
// write, rename or restored mtime changes the ctime, which programs cannot set.
type stamp struct {
	Inode uint64 `json:"inode"`
	Mtime int64  `json:"mtime"`
	Ctime int64  `json:"ctime"`
	// Read is when the content was read in full, in Unix seconds.
	Read int64 `json:"read"`
}

type stamps struct {
	Version int              `json:"version"`
	Stamps  map[string]stamp `json:"stamps"`
}

// stampKey names a record and the content it expects, so a stamp never speaks
// for a later theme of the same name. It is a hash to keep the file small.
func stampKey(r Record) string {
	h := sha256.Sum256([]byte(recordKey(r) + "\x00" + r.Checksum + "\x00" + strconv.FormatInt(r.Size, 10)))
	return hex.EncodeToString(h[:16])
}

func statStamp(f *os.File) (stamp, int64, error) {
	info, err := f.Stat()
	if err != nil {
		return stamp{}, 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() {
		return stamp{}, 0, errors.New("no file metadata")
	}
	return stamp{Inode: uint64(st.Ino), Mtime: st.Mtim.Nano(), Ctime: st.Ctim.Nano()}, info.Size(), nil
}

// settled reports whether both timestamps are safely in the past.
func (s stamp) settled(now time.Time) bool {
	return now.Sub(time.Unix(0, max(s.Mtime, s.Ctime))) >= stampSettles
}

// due reports whether the content must be read again whatever the metadata
// says. A last read in the future means the clock was wrong.
func (s stamp) due(key string, now time.Time) bool {
	spread := time.Duration(crc32.ChecksumIEEE([]byte(key))) * time.Second % rereadSpread
	age := now.Sub(time.Unix(s.Read, 0))
	return age < 0 || age >= rereadAfter+spread
}

// verifyStamped is verifyRecord, but trusts an earlier full read of a file
// whose metadata is unchanged. Only Check may use it: whatever deletes,
// replaces or publishes a theme reads the file. The caller holds e.mu.
func (e *Engine) verifyStamped(owner *os.Root, r Record) error {
	// Opening the file makes NFS fetch its current metadata.
	f, err := openTheme(owner, r)
	if err != nil {
		return err
	}
	defer f.Close()
	now, key := e.now(), stampKey(r)
	before, size, statErr := statStamp(f)
	if known, ok := e.stamps[key]; ok {
		before.Read = known.Read
		if statErr == nil && size == r.Size && before == known && before.settled(now) && !known.due(key, now) {
			return nil
		}
		delete(e.stamps, key)
		e.stampsChanged = true
	}
	if err := verifyContent(f, r); err != nil {
		return err
	}
	after, size, err := statStamp(f)
	before.Read, after.Read = now.Unix(), now.Unix()
	if statErr == nil && err == nil && size == r.Size && before == after && after.settled(now) {
		e.stamps[key] = after
		e.stampsChanged = true
	}
	return nil
}

// loadStamps reads the saved stamps. Without usable ones every theme is read
// in full again.
func loadStamps(root *os.Root) map[string]stamp {
	f, err := root.OpenFile(stampsFile, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return map[string]stamp{}
	}
	defer f.Close()
	var saved stamps
	data, err := io.ReadAll(io.LimitReader(f, maxStateBytes+1))
	if err != nil || len(data) > maxStateBytes || json.Unmarshal(data, &saved) != nil || saved.Version != protocol || saved.Stamps == nil {
		return map[string]stamp{}
	}
	return saved.Stamps
}

// SaveStamps saves what the checks since the last save learned. Runs call it
// after checking a library and every few minutes meanwhile, not once per theme.
func (e *Engine) SaveStamps() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errors.New("engine closed")
	}
	if !e.stampsChanged {
		return nil
	}
	// Leave out stamps of themes that were removed or replaced.
	current := make(map[string]stamp, len(e.stamps))
	for _, r := range e.state.Records {
		key := stampKey(r)
		if s, ok := e.stamps[key]; ok {
			current[key] = s
		}
	}
	data, err := json.Marshal(stamps{Version: protocol, Stamps: current})
	if err != nil {
		return err
	}
	if err := e.write(stampsFile, data); err != nil {
		return err
	}
	e.stamps, e.stampsChanged = current, false
	return nil
}
