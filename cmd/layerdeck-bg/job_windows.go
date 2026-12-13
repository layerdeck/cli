package main

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// hidden starts the daemon with no console window.
func hidden() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}

// killWithMe puts this process in a job object that kills every process
// in it when its last handle closes. The handle is this process's own and
// is not inherited, so it closes when the launcher ends, however it ends,
// and the daemon, started later and so in the job too, ends with it.
func killWithMe() error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return err
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		_ = windows.CloseHandle(job)
		return err
	}
	return nil // the handle stays open for the launcher's life
}
