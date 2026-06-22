// Package target describes a compilation target (architecture, vendor, OS, ABI).
//
// It is a leaf package with no dependencies on the rest of the compiler, so both
// the front end (package hcc) and the code-generation back ends can depend on it
// without forming an import cycle.
package target

import (
	"fmt"
	"strings"
)

type OperationSystem uint8

const (
	OperationSystemLinux = OperationSystem(iota + 1)
	OperationSystemDarwin
	OperationSystemWindows
)

func (o OperationSystem) String() string {
	switch o {
	case OperationSystemLinux:
		return "linux"
	case OperationSystemDarwin:
		return "darwin"
	case OperationSystemWindows:
		return "windows"
	default:
		panic("unknown OperationSystem")
	}
}

func (o *OperationSystem) ScanString(s string) error {
	switch s {
	case "linux":
		*o = OperationSystemLinux
	case "darwin":
		*o = OperationSystemDarwin
	case "windows":
		*o = OperationSystemWindows
	default:
		return fmt.Errorf("invalid OperationSystem: %s", s)
	}
	return nil
}

type Vendor uint8

const (
	VendorUnknown = Vendor(iota + 1)
	VendorPC
	VendorApple
)

func (v *Vendor) ScanString(s string) error {
	switch s {
	case "pc":
		*v = VendorPC
	case "apple":
		*v = VendorApple
	case "unknown":
		*v = VendorUnknown
	default:
		return fmt.Errorf("invalid Vendor: %s", s)
	}
	return nil
}

func (v Vendor) String() string {
	switch v {
	case VendorPC:
		return "pc"
	case VendorApple:
		return "apple"
	case VendorUnknown:
		return "unknown"
	default:
		panic("unknown Vendor")
	}
}

type Architecture uint8

const (
	ArchitectureX86_64 = Architecture(iota + 1)
	ArchitectureARM64
)

func (a *Architecture) ScanString(s string) error {
	switch s {
	case "x86_64":
		*a = ArchitectureX86_64
	case "arm64", "aarch64":
		// "aarch64" is the canonical triple spelling (e.g. aarch64-apple-darwin);
		// "arm64" is Apple's. They name the same architecture.
		*a = ArchitectureARM64
	default:
		return fmt.Errorf("invalid Architecture: %s", s)
	}
	return nil
}

func (a Architecture) String() string {
	switch a {
	case ArchitectureX86_64:
		return "x86_64"
	case ArchitectureARM64:
		return "arm64"
	default:
		panic("unknown Architecture")
	}
}

type ApplicationBinaryInterface uint8

const (
	ApplicationBinaryInterfaceGNU = ApplicationBinaryInterface(iota + 1)
)

func (a *ApplicationBinaryInterface) ScanString(s string) error {
	switch s {
	case "gnu":
		*a = ApplicationBinaryInterfaceGNU
	default:
		return fmt.Errorf("invalid ApplicationBinaryInterface: %s", s)
	}
	return nil
}

func (t ApplicationBinaryInterface) String() string {
	switch t {
	case ApplicationBinaryInterfaceGNU:
		return "gnu"
	default:
		panic("unknown ApplicationBinaryInterface")
	}
}

type Target struct {
	Vendor Vendor
	Arch   Architecture
	OS     OperationSystem
	ABI    ApplicationBinaryInterface
}

func (t *Target) ScanString(s string) error {
	parts := strings.SplitN(s, "-", 4)

	if len(parts) < 3 && len(parts) > 4 {
		return fmt.Errorf("invalid target string: %s", s)
	}

	if err := t.Arch.ScanString(parts[0]); err != nil {
		return err
	}

	if err := t.Vendor.ScanString(parts[1]); err != nil {
		return err
	}

	if err := t.OS.ScanString(parts[2]); err != nil {
		return err
	}

	if len(parts) > 3 {
		if err := t.ABI.ScanString(parts[3]); err != nil {
			return err
		}
	}

	return nil
}

func (t Target) String() string {
	var str strings.Builder
	str.WriteString(t.Arch.String())
	str.WriteString("-")
	str.WriteString(t.Vendor.String())
	str.WriteString("-")
	str.WriteString(t.OS.String())
	if t.ABI > 0 {
		str.WriteString("-")
		str.WriteString(t.ABI.String())
	}

	return str.String()
}
