package macho

// Image is the fully-selected, fully-laid-out program the writer turns into a
// Mach-O executable. The architecture code generator fills this in: machine code
// in Text, read-only literals in CStr, writable globals in Data, the libSystem
// symbols to import in Imports, and one Reloc per PC-relative site that needs a
// final address patched in once segment layout is known.
type Image struct {
	// Ident is the binary's code-signing identifier (conventionally its base name).
	Ident string

	// Text is the concatenated machine code of every function.
	Text []byte
	// Entry is the byte offset within Text of the synthesized entry (main).
	Entry uint32

	// CStr is the concatenated, NUL-terminated read-only string literals, placed in
	// __TEXT,__cstring. Reloc targets of kind RefCStr are offsets into it.
	CStr []byte

	// Data is the writable global bytes, placed in __DATA,__data. Reloc targets of
	// kind RefData are offsets into it. Globals are zero-initialized here.
	Data []byte

	// Imports are the libSystem symbol names (with leading underscore, e.g.
	// "_write") to eagerly bind, one __got slot each, in this order.
	Imports []string

	// Relocs are the sites in Text to patch after layout assigns addresses.
	Relocs []Reloc
}

// RelocKind is how a relocation site is patched into a fixed-size instruction or
// data word. The ARM64 page/pageoff pair materializes a 64-bit address from a
// PC-relative ADRP plus the low 12 bits on a following ADD or LDR.
type RelocKind int

const (
	// RelocARM64Page21 patches an ADRP with the 4 KiB page delta from the
	// instruction's page to the target's page (bits immhi/immlo).
	RelocARM64Page21 RelocKind = iota
	// RelocARM64PageOff12 patches the unscaled 12-bit immediate of an ADD (used to
	// add the target's low 12 bits to an ADRP result).
	RelocARM64PageOff12
	// RelocARM64GotLdr12 patches the scaled 12-bit immediate of an LDR (8-byte
	// scale) that loads a GOT slot pointer produced by a preceding ADRP.
	RelocARM64GotLdr12
	// RelocARM64Branch26 patches the 26-bit signed, word-scaled displacement of a
	// B or BL to a function within Text.
	RelocARM64Branch26
)

// RefKind names what a relocation points at.
type RefKind int

const (
	RefText RefKind = iota // an offset within __text (a function)
	RefCStr                // an offset within __cstring
	RefData                // an offset within __data
	RefGot                 // the __got slot for import Index
)

// Reloc is one site in Text to patch once addresses are known.
type Reloc struct {
	At   uint32 // byte offset of the instruction within Text
	Kind RelocKind
	Ref  RefKind
	// Off is the addend within the referenced section (RefText/RefCStr/RefData).
	Off int64
	// Index selects the import for RefGot.
	Index int
}
