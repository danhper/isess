//go:build darwin

package daemon

import (
	"fmt"
	"syscall"
	"unsafe"
)

// Constants from macOS <sys/resource.h> and XNU bsd/sys/resource_private.h.
const (
	iopolCmdGet = 1 // IOPOL_CMD_GET
	iopolCmdSet = 2 // IOPOL_CMD_SET

	iopolScopeProcess                    = 0 // IOPOL_SCOPE_PROCESS
	iopolTypeVFSMaterializeDatalessFiles = 3 // IOPOL_TYPE_VFS_MATERIALIZE_DATALESS_FILES
	iopolMaterializeDatalessFilesOff     = 1 // IOPOL_MATERIALIZE_DATALESS_FILES_OFF
	iopolMaterializeDatalessFilesOn      = 2 // IOPOL_MATERIALIZE_DATALESS_FILES_ON
)

// iopolParam matches XNU's struct _iopol_param_t passed to iopolicysys(2).
type iopolParam struct {
	scope  int32
	iotype int32
	policy int32
}

// enableDatalessMaterialization opts the daemon process into materializing
// cloud-synced dataless files (APFS SF_DATALESS, used by Dropbox, iCloud Drive,
// OneDrive, and Google Drive via File Provider). macOS launchd agents default
// to IOPOL_MATERIALIZE_DATALESS_FILES_OFF, causing reads of unhydrated peer
// sync objects to fail immediately with EDEADLK. Setting the policy in-process
// complements <key>MaterializeDatalessFiles</key> in the LaunchAgent plist so
// existing installations benefit on binary upgrade without reinstalling.
func enableDatalessMaterialization() error {
	return setDatalessMaterializationPolicy(iopolMaterializeDatalessFilesOn)
}

func setDatalessMaterializationPolicy(policy int32) error {
	param := iopolParam{
		scope:  iopolScopeProcess,
		iotype: iopolTypeVFSMaterializeDatalessFiles,
		policy: policy,
	}
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOPOLICYSYS,
		uintptr(iopolCmdSet),
		uintptr(unsafe.Pointer(&param)),
		0,
	)
	if errno != 0 {
		return fmt.Errorf("iopolicysys(SET, MATERIALIZE_DATALESS_FILES): %w", errno)
	}
	return nil
}

func getDatalessMaterializationPolicy() (int32, error) {
	param := iopolParam{
		scope:  iopolScopeProcess,
		iotype: iopolTypeVFSMaterializeDatalessFiles,
	}
	_, _, errno := syscall.Syscall(
		syscall.SYS_IOPOLICYSYS,
		uintptr(iopolCmdGet),
		uintptr(unsafe.Pointer(&param)),
		0,
	)
	if errno != 0 {
		return 0, fmt.Errorf("iopolicysys(GET, MATERIALIZE_DATALESS_FILES): %w", errno)
	}
	return param.policy, nil
}
