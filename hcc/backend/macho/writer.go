package macho

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
)

const (
	machHeader64Size = 32
	segCmd64Size     = 72
	sect64Size       = 80
)

func align(x, a uint64) uint64 { return (x + a - 1) &^ (a - 1) }

// layout holds the resolved file offsets and virtual addresses of every section,
// computed once so load commands, relocations, and the byte assembly all agree.
type layout struct {
	img *Image

	ncmds      uint32
	sizeOfCmds uint64
	headerEnd  uint64 // 32 + sizeOfCmds

	textSecOff, textSecAddr uint64
	cstrOff, cstrAddr       uint64
	hasCStr                 bool
	textFileSize            uint64 // == __TEXT vmsize

	hasData                 bool
	dataSegOff, dataSegAddr uint64
	dataFileSize            uint64
	gotOff, gotAddr         uint64
	hasGot                  bool
	dataOff, dataAddr       uint64
	hasGlobals              bool

	linkeditOff, linkeditAddr uint64
	bindOff, bindSize         uint64
	symOff                    uint64
	nsyms                     uint32
	indSymOff                 uint64
	strOff, strSize           uint64
	sigOff, sigSize           uint64
	codeLimit                 uint64
	totalSize                 uint64

	// segment indices as they appear in the load commands (for bind opcodes).
	dataSegIndex int
}

func cmdSizeDylinker() uint64 { return align(uint64(12+len(dyldPath)+1), 8) }
func cmdSizeDylib() uint64    { return align(uint64(24+len(libSystemPath)+1), 8) }

// computeLayout resolves all offsets/addresses without writing any bytes.
func computeLayout(img *Image) *layout {
	l := &layout{img: img}
	l.hasCStr = len(img.CStr) > 0
	l.hasGot = len(img.Imports) > 0
	l.hasGlobals = len(img.Data) > 0
	l.hasData = l.hasGot || l.hasGlobals

	// ---- count load commands and their total size ----
	nTextSects := 1
	if l.hasCStr {
		nTextSects++
	}
	nDataSects := 0
	if l.hasGot {
		nDataSects++
	}
	if l.hasGlobals {
		nDataSects++
	}

	var size uint64
	add := func(n uint64) { size += n; l.ncmds++ }
	add(segCmd64Size)                                 // __PAGEZERO
	add(segCmd64Size + uint64(nTextSects)*sect64Size) // __TEXT
	if l.hasData {
		add(segCmd64Size + uint64(nDataSects)*sect64Size) // __DATA
	}
	add(segCmd64Size) // __LINKEDIT
	if l.hasGot {
		add(48) // LC_DYLD_INFO_ONLY
	}
	add(24)                // LC_SYMTAB
	add(80)                // LC_DYSYMTAB
	add(cmdSizeDylinker()) // LC_LOAD_DYLINKER
	add(24)                // LC_UUID
	add(24)                // LC_BUILD_VERSION
	add(24)                // LC_MAIN
	add(cmdSizeDylib())    // LC_LOAD_DYLIB libSystem
	add(16)                // LC_CODE_SIGNATURE
	l.sizeOfCmds = size
	l.headerEnd = machHeader64Size + size

	// segment index bookkeeping: 0=__PAGEZERO, 1=__TEXT, then __DATA if present.
	l.dataSegIndex = 2

	// ---- __TEXT ----
	l.textSecOff = align(l.headerEnd, 16)
	l.textSecAddr = textVMBase + l.textSecOff
	segEnd := l.textSecOff + uint64(len(img.Text))
	if l.hasCStr {
		l.cstrOff = segEnd
		l.cstrAddr = textVMBase + l.cstrOff
		segEnd = l.cstrOff + uint64(len(img.CStr))
	}
	l.textFileSize = align(segEnd, pageSize)

	// ---- __DATA ----
	if l.hasData {
		l.dataSegOff = l.textFileSize
		l.dataSegAddr = textVMBase + l.textFileSize
		cur := l.dataSegOff
		if l.hasGot {
			l.gotOff = cur
			l.gotAddr = l.dataSegAddr + (cur - l.dataSegOff)
			cur += uint64(len(img.Imports)) * 8
		}
		if l.hasGlobals {
			cur = align(cur, 8)
			l.dataOff = cur
			l.dataAddr = l.dataSegAddr + (cur - l.dataSegOff)
			cur += uint64(len(img.Data))
		}
		l.dataFileSize = align(cur-l.dataSegOff, pageSize)
	}

	// ---- __LINKEDIT ----
	if l.hasData {
		l.linkeditOff = l.dataSegOff + l.dataFileSize
		l.linkeditAddr = l.dataSegAddr + l.dataFileSize
	} else {
		l.linkeditOff = l.textFileSize
		l.linkeditAddr = textVMBase + l.textFileSize
	}

	cur := l.linkeditOff
	if l.hasGot {
		l.bindOff = cur
		l.bindSize = uint64(len(buildBindInfo(l)))
		cur = align(cur+l.bindSize, 8)
	}
	l.nsyms = uint32(len(img.Imports))
	l.symOff = align(cur, 8)
	cur = l.symOff + uint64(l.nsyms)*16
	l.indSymOff = cur
	cur += uint64(l.nsyms) * 4
	l.strOff = align(cur, 8)
	_, strSize := buildStrtab(img)
	l.strSize = uint64(strSize)
	cur = l.strOff + l.strSize
	l.sigOff = align(cur, 16)
	l.codeLimit = l.sigOff
	l.sigSize = uint64(signatureSize(identOf(img), l.codeLimit))
	l.totalSize = l.sigOff + l.sigSize
	return l
}

func identOf(img *Image) string {
	if img.Ident != "" {
		return img.Ident
	}
	return "a.out"
}

// Write produces the complete Mach-O executable bytes for img.
func Write(img *Image) ([]byte, error) {
	l := computeLayout(img)

	// Patch the machine code's PC-relative sites now that addresses are known.
	text := make([]byte, len(img.Text))
	copy(text, img.Text)
	if err := patchRelocs(l, text); err != nil {
		return nil, err
	}

	buf := make([]byte, l.totalSize)

	writeHeader(l, buf)
	writeLoadCommands(l, buf)
	copy(buf[l.textSecOff:], text)
	if l.hasCStr {
		copy(buf[l.cstrOff:], img.CStr)
	}
	if l.hasGlobals {
		copy(buf[l.dataOff:], img.Data)
	}
	if l.hasGot {
		copy(buf[l.bindOff:], buildBindInfo(l))
	}
	writeSymtab(l, buf)
	strtab, _ := buildStrtab(img)
	copy(buf[l.strOff:], strtab)

	// Sign last: hashes cover buf[:codeLimit], which excludes the signature region.
	sig := buildSignature(buf, l.codeLimit, identOf(img), l.textFileSize)
	if uint64(len(sig)) != l.sigSize {
		return nil, fmt.Errorf("macho: signature size mismatch: got %d want %d", len(sig), l.sigSize)
	}
	copy(buf[l.sigOff:], sig)
	return buf, nil
}

// WriteFile writes the executable to path with mode 0755.
func WriteFile(img *Image, path string) error {
	b, err := Write(img)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o755)
}

func writeHeader(l *layout, buf []byte) {
	le := binary.LittleEndian
	le.PutUint32(buf[0:], mhMagic64)
	le.PutUint32(buf[4:], cpuTypeARM64)
	le.PutUint32(buf[8:], cpuSubARM64v8)
	le.PutUint32(buf[12:], mhExecute)
	le.PutUint32(buf[16:], l.ncmds)
	le.PutUint32(buf[20:], uint32(l.sizeOfCmds))
	le.PutUint32(buf[24:], mhNoUndefs|mhDyldLink|mhTwoLevel|mhPIE)
	le.PutUint32(buf[28:], 0)
}

// lcWriter is a cursor over the load-command region.
type lcWriter struct {
	buf []byte
	at  int
}

func (w *lcWriter) u32(v uint32) { binary.LittleEndian.PutUint32(w.buf[w.at:], v); w.at += 4 }
func (w *lcWriter) u64(v uint64) { binary.LittleEndian.PutUint64(w.buf[w.at:], v); w.at += 8 }
func (w *lcWriter) str16(s string) {
	copy(w.buf[w.at:w.at+16], s)
	w.at += 16
}
func (w *lcWriter) bytes(b []byte) { copy(w.buf[w.at:], b); w.at += len(b) }

func writeLoadCommands(l *layout, buf []byte) {
	w := &lcWriter{buf: buf, at: machHeader64Size}

	// __PAGEZERO
	seg(w, "__PAGEZERO", 0, pageZeroLen, 0, 0, 0, 0, 0)

	// __TEXT (header + load commands + __text [+ __cstring])
	nTextSects := uint32(1)
	if l.hasCStr {
		nTextSects = 2
	}
	seg(w, "__TEXT", textVMBase, l.textFileSize, 0, l.textFileSize,
		vmProtRead|vmProtExecute, vmProtRead|vmProtExecute, nTextSects)
	sect(w, "__text", "__TEXT", l.textSecAddr, uint64(len(l.img.Text)), uint32(l.textSecOff),
		2, sAttrPureInstructions|sAttrSomeInstructions, 0, 0)
	if l.hasCStr {
		sect(w, "__cstring", "__TEXT", l.cstrAddr, uint64(len(l.img.CStr)), uint32(l.cstrOff),
			0, sCStringLiterals, 0, 0)
	}

	// __DATA (__got [+ __data])
	if l.hasData {
		nDataSects := uint32(0)
		if l.hasGot {
			nDataSects++
		}
		if l.hasGlobals {
			nDataSects++
		}
		seg(w, "__DATA", l.dataSegAddr, l.dataFileSize, l.dataSegOff, l.dataFileSize,
			vmProtRead|vmProtWrite, vmProtRead|vmProtWrite, nDataSects)
		if l.hasGot {
			// reserved1 = index of this section's first entry in the indirect symbol
			// table (we put all __got entries first, so 0).
			sect(w, "__got", "__DATA", l.gotAddr, uint64(len(l.img.Imports))*8, uint32(l.gotOff),
				3, sNonLazySymbolPointers, 0, 0)
		}
		if l.hasGlobals {
			sect(w, "__data", "__DATA", l.dataAddr, uint64(len(l.img.Data)), uint32(l.dataOff),
				3, sRegular, 0, 0)
		}
	}

	// __LINKEDIT
	seg(w, "__LINKEDIT", l.linkeditAddr, align(l.totalSize-l.linkeditOff, pageSize),
		l.linkeditOff, l.totalSize-l.linkeditOff, vmProtRead, vmProtRead, 0)

	// LC_DYLD_INFO_ONLY (only bind info is non-empty)
	if l.hasGot {
		w.u32(lcDyldInfoOnly)
		w.u32(48)
		w.u32(0)                  // rebase_off
		w.u32(0)                  // rebase_size
		w.u32(uint32(l.bindOff))  // bind_off
		w.u32(uint32(l.bindSize)) // bind_size
		w.u32(0)                  // weak_bind_off
		w.u32(0)                  // weak_bind_size
		w.u32(0)                  // lazy_bind_off
		w.u32(0)                  // lazy_bind_size
		w.u32(0)                  // export_off
		w.u32(0)                  // export_size
	}

	// LC_SYMTAB
	w.u32(lcSymtab)
	w.u32(24)
	w.u32(uint32(l.symOff))
	w.u32(l.nsyms)
	w.u32(uint32(l.strOff))
	w.u32(uint32(l.strSize))

	// LC_DYSYMTAB
	w.u32(lcDysymtab)
	w.u32(80)
	w.u32(0)       // ilocalsym
	w.u32(0)       // nlocalsym
	w.u32(0)       // iextdefsym
	w.u32(0)       // nextdefsym
	w.u32(0)       // iundefsym
	w.u32(l.nsyms) // nundefsym
	w.u32(0)       // tocoff
	w.u32(0)       // ntoc
	w.u32(0)       // modtaboff
	w.u32(0)       // nmodtab
	w.u32(0)       // extrefsymoff
	w.u32(0)       // nextrefsyms
	if l.hasGot {
		w.u32(uint32(l.indSymOff)) // indirectsymoff
		w.u32(l.nsyms)             // nindirectsyms
	} else {
		w.u32(0)
		w.u32(0)
	}
	w.u32(0) // extreloff
	w.u32(0) // nextrel
	w.u32(0) // locreloff
	w.u32(0) // nlocrel

	// LC_LOAD_DYLINKER
	w.u32(lcLoadDylinker)
	w.u32(uint32(cmdSizeDylinker()))
	w.u32(12) // name offset
	dylinkerName := make([]byte, cmdSizeDylinker()-12)
	copy(dylinkerName, dyldPath)
	w.bytes(dylinkerName)

	// LC_UUID (deterministic, derived from the content)
	w.u32(lcUUID)
	w.u32(24)
	w.bytes(contentUUID(l.img))

	// LC_BUILD_VERSION (target macOS 11.0, sdk 11.0; no tools)
	w.u32(lcBuildVersion)
	w.u32(24)
	w.u32(platformMacOS)
	w.u32(11 << 16) // minos 11.0.0
	w.u32(11 << 16) // sdk 11.0.0
	w.u32(0)        // ntools

	// LC_MAIN
	w.u32(lcMain)
	w.u32(24)
	w.u64(l.textSecOff + uint64(l.img.Entry)) // entryoff (file offset of main)
	w.u64(0)                                  // stacksize

	// LC_LOAD_DYLIB libSystem
	w.u32(lcLoadDylib)
	w.u32(uint32(cmdSizeDylib()))
	w.u32(24) // name offset
	w.u32(0)  // timestamp
	w.u32(0)  // current_version
	w.u32(0)  // compatibility_version
	dylibName := make([]byte, cmdSizeDylib()-24)
	copy(dylibName, libSystemPath)
	w.bytes(dylibName)

	// LC_CODE_SIGNATURE
	w.u32(lcCodeSignature)
	w.u32(16)
	w.u32(uint32(l.sigOff))
	w.u32(uint32(l.sigSize))

	if uint64(w.at) != l.headerEnd {
		panic(fmt.Sprintf("macho: load command size mismatch: wrote %d, expected %d", w.at, l.headerEnd))
	}
}

func seg(w *lcWriter, name string, vmaddr, vmsize, fileoff, filesize uint64, maxprot, initprot, nsects uint32) {
	w.u32(lcSegment64)
	w.u32(uint32(segCmd64Size + nsects*sect64Size))
	w.str16(name)
	w.u64(vmaddr)
	w.u64(vmsize)
	w.u64(fileoff)
	w.u64(filesize)
	w.u32(maxprot)
	w.u32(initprot)
	w.u32(nsects)
	w.u32(0) // flags
}

func sect(w *lcWriter, name, segname string, addr, size uint64, offset, alignLog2, flags, reserved1, reserved2 uint32) {
	w.str16(name)
	w.str16(segname)
	w.u64(addr)
	w.u64(size)
	w.u32(offset)
	w.u32(alignLog2)
	w.u32(0) // reloff
	w.u32(0) // nreloc
	w.u32(flags)
	w.u32(reserved1)
	w.u32(reserved2)
	w.u32(0) // reserved3
}

func writeSymtab(l *layout, buf []byte) {
	if l.nsyms == 0 {
		return
	}
	le := binary.LittleEndian
	_, _ = buildStrtab(l.img)
	strx := strtabIndices(l.img)
	for i := range l.img.Imports {
		off := int(l.symOff) + i*16
		le.PutUint32(buf[off:], strx[i])               // n_strx
		buf[off+4] = nExt | nUndf                      // n_type
		buf[off+5] = 0                                 // n_sect
		le.PutUint16(buf[off+6:], libSystemOrdinal<<8) // n_desc (library ordinal)
		le.PutUint64(buf[off+8:], 0)                   // n_value
	}
	// Indirect symbol table: __got slot i -> symbol i.
	for i := range l.img.Imports {
		le.PutUint32(buf[int(l.indSymOff)+i*4:], uint32(i))
	}
}

// buildStrtab returns the string table (leading NUL, then each import name) and
// its length.
func buildStrtab(img *Image) ([]byte, int) {
	b := []byte{0}
	for _, name := range img.Imports {
		b = append(b, []byte(name)...)
		b = append(b, 0)
	}
	return b, len(b)
}

// strtabIndices returns the n_strx for each import, matching buildStrtab.
func strtabIndices(img *Image) []uint32 {
	idx := make([]uint32, len(img.Imports))
	pos := uint32(1)
	for i, name := range img.Imports {
		idx[i] = pos
		pos += uint32(len(name)) + 1
	}
	return idx
}

// buildBindInfo emits dyld bind opcodes that eagerly fill each __got slot with
// the address of its libSystem import.
func buildBindInfo(l *layout) []byte {
	img := l.img
	var b []byte
	b = append(b, bindOpcodeSetDylibOrdinalImm|libSystemOrdinal)
	b = append(b, bindOpcodeSetTypeImm|bindTypePointer)
	// Address = __DATA.vmaddr + offset-within-segment of __got (the start of __DATA).
	b = append(b, bindOpcodeSetSegmentAndOffsetUleb|byte(l.dataSegIndex))
	b = appendUleb(b, l.gotAddr-l.dataSegAddr)
	for _, name := range img.Imports {
		b = append(b, bindOpcodeSetSymbolTrailingFlagsImm|bindSymbolFlagsNone)
		b = append(b, []byte(name)...)
		b = append(b, 0)
		b = append(b, bindOpcodeDoBind) // binds here, then advances by a pointer
	}
	b = append(b, bindOpcodeDone)
	return b
}

func appendUleb(b []byte, v uint64) []byte {
	for {
		c := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			c |= 0x80
		}
		b = append(b, c)
		if v == 0 {
			return b
		}
	}
}

func contentUUID(img *Image) []byte {
	h := sha256.New()
	h.Write(img.Text)
	h.Write(img.CStr)
	h.Write(img.Data)
	sum := h.Sum(nil)
	u := make([]byte, 16)
	copy(u, sum[:16])
	// Stamp RFC 4122 version (4) and variant bits so tools accept it.
	u[6] = (u[6] & 0x0f) | 0x40
	u[8] = (u[8] & 0x3f) | 0x80
	return u
}
