//go:build windows

package config

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

const (
	sddlRevision1                    = 1
	seFileObject                     = 1
	daclSecurityInformation          = 0x00000004
	protectedDaclSecurityInformation = 0x80000000
)

var (
	advapi32                                 = syscall.NewLazyDLL("advapi32.dll")
	kernel32                                 = syscall.NewLazyDLL("kernel32.dll")
	procConvertStringSDToSDW                 = advapi32.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
	procGetSecurityDescriptorDacl            = advapi32.NewProc("GetSecurityDescriptorDacl")
	procSetNamedSecurityInfoW                = advapi32.NewProc("SetNamedSecurityInfoW")
	procLocalFree                            = kernel32.NewProc("LocalFree")
)

func restrictTempFile(f *os.File) error {
	return restrictFilePath(f.Name())
}

// restrictFilePath applies a protected owner-only DACL (D:P(A;;FA;;;<ownerSID>))
// to path so other local accounts cannot read stored secrets.
func restrictFilePath(path string) error {
	token, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		return fmt.Errorf("open process token: %w", err)
	}
	defer token.Close()

	tu, err := token.GetTokenUser()
	if err != nil {
		return fmt.Errorf("get token user: %w", err)
	}
	sidStr, err := tu.User.Sid.String()
	if err != nil {
		return fmt.Errorf("format user SID: %w", err)
	}

	sddl := fmt.Sprintf("D:P(A;;FA;;;%s)", sidStr)
	sddlUTF16, err := syscall.UTF16PtrFromString(sddl)
	if err != nil {
		return fmt.Errorf("encode SDDL: %w", err)
	}

	var sd uintptr
	r1, _, callErr := procConvertStringSDToSDW.Call(
		uintptr(unsafe.Pointer(sddlUTF16)),
		sddlRevision1,
		uintptr(unsafe.Pointer(&sd)),
		0,
	)
	if r1 == 0 {
		return fmt.Errorf("convert SDDL to security descriptor: %w", callErr)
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
		return fmt.Errorf("extract DACL from security descriptor: %w", callErr)
	}

	pathUTF16, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("encode path %q: %w", path, err)
	}

	ret, _, _ := procSetNamedSecurityInfoW.Call(
		uintptr(unsafe.Pointer(pathUTF16)),
		seFileObject,
		daclSecurityInformation|protectedDaclSecurityInformation,
		0,
		0,
		dacl,
		0,
	)
	if ret != 0 {
		return fmt.Errorf("set owner-only DACL on %q: %w", path, syscall.Errno(ret))
	}
	return nil
}
