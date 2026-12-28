package messageindex

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func sameFileStamp(a, b axdir.FileStamp) bool {
	return a.Valid && b.Valid &&
		a.Dev == b.Dev &&
		a.Ino == b.Ino &&
		a.Size == b.Size &&
		a.MTimeSec == b.MTimeSec &&
		a.MTimeNsec == b.MTimeNsec &&
		a.CTimeSec == b.CTimeSec &&
		a.CTimeNsec == b.CTimeNsec &&
		a.HasCTime == b.HasCTime &&
		a.IsReg == b.IsReg &&
		a.IsDir == b.IsDir
}

// openCodeStamp binds a cached OpenCode SQLite snapshot to the main database,
// WAL, and SHM files plus their SQLite/WAL/WalIndexHdr header bytes.
type openCodeStamp struct {
	db        axdir.FileStamp
	dbHeader  [100]byte
	hasWAL    bool
	wal       axdir.FileStamp
	walHeader [32]byte
	hasSHM    bool
	shm       axdir.FileStamp
	shmHeader [96]byte
}

func readFileStampAndHeader(path string, hdr []byte) (st axdir.FileStamp, exists bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return axdir.FileStamp{}, false, nil
		}
		return axdir.FileStamp{}, false, err
	}
	defer f.Close()
	st, err = axdir.StatOpenFile(f)
	if err != nil {
		return axdir.FileStamp{}, true, err
	}
	if !st.IsReg {
		return axdir.FileStamp{}, true, os.ErrNotExist
	}
	if len(hdr) > 0 && st.Size > 0 {
		n := min(int64(len(hdr)), st.Size)
		if _, rErr := f.ReadAt(hdr[:n], 0); rErr != nil && !errors.Is(rErr, io.EOF) {
			return axdir.FileStamp{}, true, rErr
		}
	}
	return st, true, nil
}

// readOpenCodeStamp inspects dbPath and its SQLite WAL/SHM/journal sidecars.
// cacheable is false when the DB cannot be safely stamped (for example, an
// active rollback journal, torn SHM header, or platform without ctime).
func readOpenCodeStamp(dbPath string) (st openCodeStamp, cacheable bool, err error) {
	start := time.Now()
	dbSt, exists, err := readFileStampAndHeader(dbPath, st.dbHeader[:])
	if err != nil {
		return openCodeStamp{}, false, err
	}
	if !exists {
		return openCodeStamp{}, false, os.ErrNotExist
	}
	st.db = dbSt
	if !dbSt.Valid || !dbSt.HasCTime {
		return st, false, nil
	}

	walSt, walExists, wErr := readFileStampAndHeader(dbPath+"-wal", st.walHeader[:])
	if wErr != nil || (walExists && (!walSt.Valid || !walSt.HasCTime)) {
		return st, false, nil
	}
	st.hasWAL, st.wal = walExists, walSt

	shmSt, shmExists, sErr := readFileStampAndHeader(dbPath+"-shm", st.shmHeader[:])
	if sErr != nil || (shmExists && (!shmSt.Valid || !shmSt.HasCTime || shmSt.Size < int64(len(st.shmHeader)) || !bytes.Equal(st.shmHeader[:48], st.shmHeader[48:]))) {
		return st, false, nil
	}
	st.hasSHM, st.shm = shmExists, shmSt

	if jInfo, jErr := os.Stat(dbPath + "-journal"); jErr == nil {
		if jInfo.Size() > 0 {
			return st, false, nil
		}
	} else if !errors.Is(jErr, os.ErrNotExist) {
		return st, false, nil
	}
	return st, st.settledAt(start), nil
}

func (s openCodeStamp) settledAt(at time.Time) bool {
	if !s.db.SettledAt(at) {
		return false
	}
	if s.hasWAL && !s.wal.SettledAt(at) {
		return false
	}
	if s.hasSHM && !s.shm.SettledAt(at) {
		return false
	}
	return true
}

func appendFileStamp(buf []byte, s axdir.FileStamp) []byte {
	var b [57]byte
	if s.Valid {
		b[0] |= 1
	}
	if s.HasCTime {
		b[0] |= 2
	}
	if s.IsReg {
		b[0] |= 4
	}
	if s.IsDir {
		b[0] |= 8
	}
	binary.LittleEndian.PutUint64(b[1:9], s.Dev)
	binary.LittleEndian.PutUint64(b[9:17], s.Ino)
	binary.LittleEndian.PutUint64(b[17:25], uint64(s.Size))
	binary.LittleEndian.PutUint64(b[25:33], uint64(s.MTimeSec))
	binary.LittleEndian.PutUint64(b[33:41], uint64(s.MTimeNsec))
	binary.LittleEndian.PutUint64(b[41:49], uint64(s.CTimeSec))
	binary.LittleEndian.PutUint64(b[49:57], uint64(s.CTimeNsec))
	return append(buf, b[:]...)
}

func (s openCodeStamp) encode() []byte {
	buf := make([]byte, 0, 57*3+100+32+96+4)
	buf = append(buf, 1) // encoding version
	buf = appendFileStamp(buf, s.db)
	buf = append(buf, s.dbHeader[:]...)
	if s.hasWAL {
		buf = append(buf, 1)
		buf = appendFileStamp(buf, s.wal)
		buf = append(buf, s.walHeader[:]...)
	} else {
		buf = append(buf, 0)
	}
	if s.hasSHM {
		buf = append(buf, 1)
		buf = appendFileStamp(buf, s.shm)
		buf = append(buf, s.shmHeader[:]...)
	} else {
		buf = append(buf, 0)
	}
	return buf
}
