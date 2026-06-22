package macho

import (
	"encoding/binary"
	"fmt"
)

// patchRelocs resolves every relocation site in text now that segment addresses
// are fixed. All patched instructions are PC-relative, so the resulting image is
// position-independent.
func patchRelocs(l *layout, text []byte) error {
	for _, r := range l.img.Relocs {
		target, err := l.targetAddr(r)
		if err != nil {
			return err
		}
		pc := l.textSecAddr + uint64(r.At)
		word := binary.LittleEndian.Uint32(text[r.At:])
		switch r.Kind {
		case RelocARM64Page21:
			pageDelta := int64(target>>12) - int64(pc>>12)
			word = setADRPImm(word, pageDelta)
		case RelocARM64PageOff12:
			word = setImm12(word, uint32(target&0xfff))
		case RelocARM64GotLdr12:
			lo := target & 0xfff
			if lo%8 != 0 {
				return fmt.Errorf("macho: GOT LDR offset %#x not 8-aligned", lo)
			}
			word = setImm12(word, uint32(lo/8))
		case RelocARM64Branch26:
			delta := int64(target) - int64(pc)
			if delta&0x3 != 0 {
				return fmt.Errorf("macho: branch target %#x not 4-aligned", target)
			}
			imm := delta >> 2
			if imm < -(1<<25) || imm >= (1<<25) {
				return fmt.Errorf("macho: branch out of range: %#x", delta)
			}
			word = (word &^ 0x03ffffff) | uint32(imm&0x03ffffff)
		default:
			return fmt.Errorf("macho: unknown reloc kind %d", r.Kind)
		}
		binary.LittleEndian.PutUint32(text[r.At:], word)
	}
	return nil
}

func (l *layout) targetAddr(r Reloc) (uint64, error) {
	switch r.Ref {
	case RefText:
		return l.textSecAddr + uint64(r.Off), nil
	case RefCStr:
		if !l.hasCStr {
			return 0, fmt.Errorf("macho: RefCStr reloc but no __cstring")
		}
		return l.cstrAddr + uint64(r.Off), nil
	case RefData:
		if !l.hasGlobals {
			return 0, fmt.Errorf("macho: RefData reloc but no __data")
		}
		return l.dataAddr + uint64(r.Off), nil
	case RefGot:
		if !l.hasGot {
			return 0, fmt.Errorf("macho: RefGot reloc but no __got")
		}
		return l.gotAddr + uint64(r.Index)*8, nil
	default:
		return 0, fmt.Errorf("macho: unknown reloc ref %d", r.Ref)
	}
}

// setADRPImm writes the signed 21-bit page delta into an ADRP word (immlo at
// bits 30:29, immhi at bits 23:5).
func setADRPImm(word uint32, pageDelta int64) uint32 {
	v := uint32(pageDelta & 0x1fffff)
	immlo := v & 0x3
	immhi := (v >> 2) & 0x7ffff
	word &^= (0x3 << 29) | (0x7ffff << 5)
	return word | (immlo << 29) | (immhi << 5)
}

// setImm12 writes a 12-bit immediate into bits 21:10 (ADD/LDR unsigned offset).
func setImm12(word uint32, imm uint32) uint32 {
	word &^= 0xfff << 10
	return word | ((imm & 0xfff) << 10)
}
