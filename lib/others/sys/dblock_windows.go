package sys

import (
	"os"
	"syscall"
)

var (
	DbLockFileName string
	DbLockFileHndl *os.File
)

const _ERROR_SHARING_VIOLATION = syscall.Errno(32)

// LockDatabaseDir opens <GocoinHomeDir>.lock with no sharing allowed, so no other
// process can open it until our handle is closed (also when the process dies).
func LockDatabaseDir(GocoinHomeDir string) {
	os.MkdirAll(GocoinHomeDir, 0770)
	DbLockFileName = GocoinHomeDir + ".lock"
	name, e := syscall.UTF16PtrFromString(DbLockFileName)
	if e == nil {
		var h syscall.Handle
		h, e = syscall.CreateFile(name, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil,
			syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
		if e == nil {
			DbLockFileHndl = os.NewFile(uintptr(h), DbLockFileName)
			return
		}
	}
	println(e.Error())
	if e == _ERROR_SHARING_VIOLATION {
		println("Could not lock the database folder for writing. Another instance might be running.")
	} else {
		println("Could not lock the database folder for writing, using file:", DbLockFileName)
	}
	os.Exit(1)
}

func UnlockDatabaseDir() {
	DbLockFileHndl.Close()
}
