//go:build windows

package stream

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

const enumCurrentSettings = ^uint32(0) // ENUM_CURRENT_SETTINGS (-1)

// devModeW mirrors Win32 DEVMODEW (220 bytes) for EnumDisplaySettingsW.
type devModeW struct {
	dmDeviceName       [32]uint16
	dmSpecVersion      uint16
	dmDriverVersion    uint16
	dmSize             uint16
	dmDriverExtra      uint16
	dmFields           uint32
	dmPositionX        int32
	dmPositionY        int32
	dmDisplayOrient    uint32
	dmDisplayFixedOut  uint32
	dmColor            int16
	dmDuplex           int16
	dmYResolution      int16
	dmTTOption         int16
	dmCollate          int16
	dmFormName         [32]uint16
	dmLogPixels        uint16
	dmBitsPerPel       uint32
	dmPelsWidth        uint32
	dmPelsHeight       uint32
	dmDisplayFlags     uint32
	dmDisplayFrequency uint32
	dmICMMethod        uint32
	dmICMIntent        uint32
	dmMediaType        uint32
	dmDitherType       uint32
	dmReserved1        uint32
	dmReserved2        uint32
	dmPanningWidth     uint32
	dmPanningHeight    uint32
}

var (
	user32DLL           = syscall.NewLazyDLL("user32.dll")
	procEnumDisplaySetW = user32DLL.NewProc("EnumDisplaySettingsW")
)

func detectPrimaryDisplayOS() (DisplayMode, error) {
	var dm devModeW
	dm.dmSize = uint16(unsafe.Sizeof(dm))
	ret, _, callErr := procEnumDisplaySetW.Call(
		0, // NULL = primary display device
		uintptr(enumCurrentSettings),
		uintptr(unsafe.Pointer(&dm)),
	)
	if ret == 0 {
		if errno, ok := callErr.(syscall.Errno); ok && errno != 0 {
			return DisplayMode{}, fmt.Errorf("EnumDisplaySettingsW failed: %w", errno)
		}
		return DisplayMode{}, errors.New("EnumDisplaySettingsW failed to query primary display settings")
	}
	w := int(dm.dmPelsWidth)
	h := int(dm.dmPelsHeight)
	if w < config.MinResWidth || w > config.MaxResWidth || h < config.MinResHeight || h > config.MaxResHeight {
		return DisplayMode{}, fmt.Errorf(
			"detected primary display resolution %dx%d is outside supported bounds (%dx%d to %dx%d)",
			w, h, config.MinResWidth, config.MinResHeight, config.MaxResWidth, config.MaxResHeight,
		)
	}
	hz := int(dm.dmDisplayFrequency)
	if hz < config.MinGameFPS || hz > config.MaxGameFPS {
		hz = 0
	}
	return DisplayMode{
		Width:     w,
		Height:    h,
		RefreshHz: hz,
	}, nil
}
