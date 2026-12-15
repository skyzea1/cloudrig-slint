//go:build windows

package config

import (
	"os"
	"syscall"
	"testing"
	"unsafe"
)

const (
	unprotectedDaclSecurityInformation = 0x20000000
	seDaclPresent                      = 0x0004
	seDaclProtected                    = 0x1000
	aclSizeInformationClass            = 2
	accessAllowedAceType               = 0
	inheritedAceFlag                   = 0x10
	fileAllAccessMask                  = 0x001F01FF
)

var (
	procGetNamedSecurityInfoW        = advapi32.NewProc("GetNamedSecurityInfoW")
	procGetSecurityDescriptorControl = advapi32.NewProc("GetSecurityDescriptorControl")
	procGetAclInformation            = advapi32.NewProc("GetAclInformation")
	procGetAce                       = advapi32.NewProc("GetAce")
	procEqualSid                     = advapi32.NewProc("EqualSid")
)

type aclSizeInformation struct {
	AceCount      uint32
	AclBytesInUse uint32
	AclBytesFree  uint32
}

type aceHeader struct {
	AceType  byte
	AceFlags byte
	AceSize  uint16
}

type accessAllowedAce struct {
	Header   aceHeader
	Mask     uint32
	SidStart uint32
}

func makeLoosePermissions(t *testing.T, path string) {
	t.Helper()

	sddlUTF16, err := syscall.UTF16PtrFromString("D:(A;;FA;;;WD)")
	if err != nil {
		t.Fatalf("encode loose SDDL: %v", err)
	}

	var sd uintptr
	r1, _, callErr := procConvertStringSDToSDW.Call(
		uintptr(unsafe.Pointer(sddlUTF16)),
		sddlRevision1,
		uintptr(unsafe.Pointer(&sd)),
		0,
	)
	if r1 == 0 {
		t.Fatalf("convert loose SDDL to security descriptor: %v", callErr)
	}
	defer procLocalFree.Call(sd)

	var daclPresent int32
	var dacl uintptr
	var daclDefaulted int32
	r1, _, callErr = procGetSecurityDescriptorDacl.Call(
		sd,
		uintptr(unsafe.Pointer(&daclPresent)),
		uintptr(unsafe.Pointer(&dacl)),
		uintptr(unsafe.Pointer(&daclDefaulted)),
	)
	if r1 == 0 || daclPresent == 0 {
		t.Fatalf("extract loose DACL: %v", callErr)
	}

	pathUTF16, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("encode path %q: %v", path, err)
	}
	ret, _, _ := procSetNamedSecurityInfoW.Call(
		uintptr(unsafe.Pointer(pathUTF16)),
		seFileObject,
		daclSecurityInformation|unprotectedDaclSecurityInformation,
		0,
		0,
		dacl,
		0,
	)
	if ret != 0 {
		t.Fatalf("set loose DACL on %q: %v", path, syscall.Errno(ret))
	}
}

func assertOwnerOnlyPermissions(t *testing.T, path string) {
	t.Helper()

	token, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		t.Fatalf("open process token: %v", err)
	}
	defer token.Close()

	tu, err := token.GetTokenUser()
	if err != nil {
		t.Fatalf("get token user: %v", err)
	}

	pathUTF16, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("encode path %q: %v", path, err)
	}

	var dacl uintptr
	var sd uintptr
	ret, _, _ := procGetNamedSecurityInfoW.Call(
		uintptr(unsafe.Pointer(pathUTF16)),
		seFileObject,
		daclSecurityInformation,
		0,
		0,
		uintptr(unsafe.Pointer(&dacl)),
		0,
		uintptr(unsafe.Pointer(&sd)),
	)
	if ret != 0 {
		t.Fatalf("GetNamedSecurityInfoW(%q): %v", path, syscall.Errno(ret))
	}
	defer procLocalFree.Call(sd)

	var control uint16
	var revision uint32
	r1, _, callErr := procGetSecurityDescriptorControl.Call(
		sd,
		uintptr(unsafe.Pointer(&control)),
		uintptr(unsafe.Pointer(&revision)),
	)
	if r1 == 0 {
		t.Fatalf("GetSecurityDescriptorControl(%q): %v", path, callErr)
	}
	if control&seDaclPresent == 0 {
		t.Fatalf("expected SE_DACL_PRESENT on %q, control=0x%04x", path, control)
	}
	if control&seDaclProtected == 0 {
		t.Fatalf("expected SE_DACL_PROTECTED on %q to block inherited ACEs, control=0x%04x", path, control)
	}
	if dacl == 0 {
		t.Fatalf("expected non-nil DACL on %q", path)
	}

	var sizeInfo aclSizeInformation
	r1, _, callErr = procGetAclInformation.Call(
		dacl,
		uintptr(unsafe.Pointer(&sizeInfo)),
		unsafe.Sizeof(sizeInfo),
		aclSizeInformationClass,
	)
	if r1 == 0 {
		t.Fatalf("GetAclInformation(%q): %v", path, callErr)
	}
	if sizeInfo.AceCount != 1 {
		t.Fatalf("expected exactly 1 ACE on %q, got %d", path, sizeInfo.AceCount)
	}

	var ace *accessAllowedAce
	r1, _, callErr = procGetAce.Call(dacl, 0, uintptr(unsafe.Pointer(&ace)))
	if r1 == 0 || ace == nil {
		t.Fatalf("GetAce(%q, 0): %v", path, callErr)
	}
	if ace.Header.AceType != accessAllowedAceType {
		t.Fatalf("expected ACCESS_ALLOWED_ACE_TYPE on %q, got %d", path, ace.Header.AceType)
	}
	if ace.Header.AceFlags&inheritedAceFlag != 0 {
		t.Fatalf("expected non-inherited ACE on %q, flags=0x%02x", path, ace.Header.AceFlags)
	}
	if ace.Mask != fileAllAccessMask {
		t.Fatalf("expected FILE_ALL_ACCESS (0x%08x) on %q, got 0x%08x", uint32(fileAllAccessMask), path, ace.Mask)
	}

	r1, _, _ = procEqualSid.Call(
		uintptr(unsafe.Pointer(&ace.SidStart)),
		uintptr(unsafe.Pointer(tu.User.Sid)),
	)
	if r1 == 0 {
		t.Fatalf("expected ACE trustee SID on %q to match current user SID", path)
	}
}

func createPredictableTmpTarget(t *testing.T, envPath, decoyPath string) string {
	t.Helper()
	tmpPath := envPath + ".tmp"
	if err := os.Symlink(decoyPath, tmpPath); err == nil {
		return decoyPath
	}
	// On non-elevated Windows hosts without Developer Mode, symlink creation
	// requires SeCreateSymbolicLinkPrivilege; fall back to a pre-created
	// regular file at the predictable .env.tmp path and verify it stays untouched.
	if err := os.WriteFile(tmpPath, []byte("untouched"), 0o600); err != nil {
		t.Fatalf("create predictable tmp file %s: %v", tmpPath, err)
	}
	return tmpPath
}
