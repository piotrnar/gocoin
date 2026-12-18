//go:build !windows

package sys

import (
	"os"
	"syscall"
)

var (
	DbLockFileName string
	DbLockFileHndl *os.File
)

// LockDatabaseDir takes an exclusive flock on <GocoinHomeDir>.lock
// The kernel releases the lock when the process dies, so a stale file is harmless.
// The file is never removed, since flock locks the inode, not the name:
// unlinking it would let another instance lock a fresh file while one still runs.
func LockDatabaseDir(GocoinHomeDir string) {
	var e error
	os.MkdirAll(GocoinHomeDir, 0770)
	DbLockFileName = GocoinHomeDir + ".lock"
	if DbLockFileHndl, e = os.OpenFile(DbLockFileName, os.O_RDWR|os.O_CREATE, 0660); e == nil {
		if e = syscall.Flock(int(DbLockFileHndl.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e == nil {
			return
		}
		DbLockFileHndl.Close()
	}
	println(e.Error())
	if e == syscall.EWOULDBLOCK {
		println("Could not lock the database folder for writing. Another instance is running.")
	} else {
		println("Could not lock the database folder for writing, using file:", DbLockFileName)
	}
	os.Exit(1)
}

func UnlockDatabaseDir() {
	DbLockFileHndl.Close() // releases the flock
}
