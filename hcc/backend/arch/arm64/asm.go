package arm64

import (
	"encoding/binary"

	"github.com/adam-soph/solomon/hcc/backend/macho"
)

// Asm is a growable machine-code buffer that records relocation sites as it goes.
// Code generation emits into it; the macho writer consumes Code() and Relocs().
type Asm struct {
	code   []byte
	relocs []macho.Reloc
}

// Code returns the encoded bytes so far.
func (a *Asm) Code() []byte { return a.code }

// Relocs returns the recorded relocation sites.
func (a *Asm) Relocs() []macho.Reloc { return a.relocs }

// Len is the current byte offset (where the next instruction will be emitted).
func (a *Asm) Len() int { return len(a.code) }

// emit appends one instruction word and returns its byte offset.
func (a *Asm) emit(word uint32) int {
	at := len(a.code)
	a.code = binary.LittleEndian.AppendUint32(a.code, word)
	return at
}

func (a *Asm) addReloc(at int, kind macho.RelocKind, ref macho.RefKind, off int64, index int) {
	a.relocs = append(a.relocs, macho.Reloc{At: uint32(at), Kind: kind, Ref: ref, Off: off, Index: index})
}

// wordAt reads the instruction word previously emitted at byte offset off.
func (a *Asm) wordAt(off int) uint32 { return binary.LittleEndian.Uint32(a.code[off:]) }

// setWordAt overwrites the instruction word at byte offset off (for local
// branch-displacement patching).
func (a *Asm) setWordAt(off int, word uint32) { binary.LittleEndian.PutUint32(a.code[off:], word) }

// ---- frame ----

// Prologue saves FP/LR and opens a frame of frameSize bytes (16-byte aligned).
// It emits `stp x29,x30,[sp,#-16]!; mov x29,sp` and, if needed, `sub sp,sp,#n`.
func (a *Asm) Prologue(frameSize int32) {
	a.emit(encStpPre(FP, LR, SP, -16))
	a.emit(encAddImm(true, FP, SP, 0)) // mov x29, sp
	a.adjustSP(uint32(frameSize), true)
}

// Epilogue restores the frame and FP/LR and returns.
func (a *Asm) Epilogue(frameSize int32) {
	a.adjustSP(uint32(frameSize), false)
	a.emit(encLdpPost(FP, LR, SP, 16))
	a.emit(encRet())
}

// adjustSP grows (sub) or shrinks (add) the stack by imm bytes, using a shifted
// high part plus a low part so frames larger than 4 KiB are handled correctly.
func (a *Asm) adjustSP(imm uint32, grow bool) {
	if imm == 0 {
		return
	}
	hi := (imm >> 12) & 0xfff
	lo := imm & 0xfff
	if grow {
		if hi != 0 {
			a.emit(encSubImmS(true, SP, SP, hi, true))
		}
		if lo != 0 {
			a.emit(encSubImmS(true, SP, SP, lo, false))
		}
	} else {
		if hi != 0 {
			a.emit(encAddImmS(true, SP, SP, hi, true))
		}
		if lo != 0 {
			a.emit(encAddImmS(true, SP, SP, lo, false))
		}
	}
}

// ---- simple data processing ----

func (a *Asm) AddImm(rd, rn Reg, imm uint32) { a.emit(encAddImm(true, rd, rn, imm)) }
func (a *Asm) SubImm(rd, rn Reg, imm uint32) { a.emit(encSubImm(true, rd, rn, imm)) }

// MovReg copies Xn to Xd (via ORR Xd, XZR, Xn would be needed for non-SP; ADD #0
// covers SP and is uniform).
func (a *Asm) MovReg(rd, rn Reg) { a.emit(encAddImm(true, rd, rn, 0)) }

// MovImm materializes a 64-bit constant into rd with a movz/movk sequence.
func (a *Asm) MovImm(rd Reg, val uint64) {
	if val == 0 {
		a.emit(encMovz(true, rd, 0, 0))
		return
	}
	// Use MOVN for an all-ones-ish value to keep small negatives compact.
	if int64(val) < 0 && int64(val) >= -0x10000 {
		a.emit(encMovn(true, rd, uint32(^val)&0xffff, 0))
		return
	}
	first := true
	for shift := uint(0); shift < 64; shift += 16 {
		chunk := uint32((val >> shift) & 0xffff)
		if chunk == 0 {
			continue
		}
		if first {
			a.emit(encMovz(true, rd, chunk, shift))
			first = false
		} else {
			a.emit(encMovk(true, rd, chunk, shift))
		}
	}
	if first { // val had no non-zero chunk above; handled by the val==0 case
		a.emit(encMovz(true, rd, 0, 0))
	}
}

// ---- pc-relative address materialization ----

// leaSection loads the address of section-offset off (in __cstring or __data)
// into rd via ADRP + ADD, recording the page and page-offset relocations.
func (a *Asm) leaSection(rd Reg, ref macho.RefKind, off int64) {
	at := a.emit(encAdrp(rd))
	a.addReloc(at, macho.RelocARM64Page21, ref, off, 0)
	at = a.emit(encAddImm(true, rd, rd, 0))
	a.addReloc(at, macho.RelocARM64PageOff12, ref, off, 0)
}

// LeaCStr loads the address of __cstring[off] into rd.
func (a *Asm) LeaCStr(rd Reg, off int64) { a.leaSection(rd, macho.RefCStr, off) }

// LeaData loads the address of __data[off] into rd.
func (a *Asm) LeaData(rd Reg, off int64) { a.leaSection(rd, macho.RefData, off) }

// LoadGot loads the bound import pointer from __got[index] into rd via
// ADRP + LDR, recording the GOT page and page-offset relocations.
func (a *Asm) LoadGot(rd Reg, index int) {
	at := a.emit(encAdrp(rd))
	a.addReloc(at, macho.RelocARM64Page21, macho.RefGot, 0, index)
	at = a.emit(encLdr64(rd, rd, 0))
	a.addReloc(at, macho.RelocARM64GotLdr12, macho.RefGot, 0, index)
}

// ---- calls ----

// Blr calls through a register.
func (a *Asm) Blr(rn Reg) { a.emit(encBlr(rn)) }

// CallImport loads import index into IP0 and calls it.
func (a *Asm) CallImport(index int) {
	a.LoadGot(IP0, index)
	a.Blr(IP0)
}
