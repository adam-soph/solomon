package macho

import (
	"crypto/sha256"
	"encoding/binary"
)

// On Apple Silicon every executable must carry a valid code signature or the
// kernel (AMFI) kills it at exec time. An ad-hoc signature is self-referential:
// it embeds SHA-256 hashes of every page of the file and is not tied to any
// identity. This mirrors what Go's cmd/internal/codesign emits for internally
// linked binaries.

// The fixed CodeDirectory header is 88 bytes for version 0x20400 (through the
// exec-segment fields). It is followed by the identifier string, then the code
// page hashes. We emit no special slots (no requirements/entitlements).
const codeDirectoryHeaderLen = 88

// codeSlotCount is the number of 4 KiB hash pages covering codeLimit bytes.
func codeSlotCount(codeLimit uint64) uint32 {
	return uint32((codeLimit + csPageSize - 1) / csPageSize)
}

// signatureSize is the exact byte length of the ad-hoc signature blob for a file
// of codeLimit bytes signed under ident. It depends only on those two inputs, so
// the writer can reserve space before computing the hashes.
func signatureSize(ident string, codeLimit uint64) uint32 {
	identLen := len(ident) + 1 // NUL terminator
	cdLen := codeDirectoryHeaderLen + identLen + int(codeSlotCount(codeLimit))*csHashSizeSHA256
	const superHeader = 12 + 8 // SuperBlob header + one BlobIndex
	return uint32(superHeader + cdLen)
}

// buildSignature returns the embedded-signature SuperBlob covering file[:codeLimit].
// The caller has already reserved exactly signatureSize(ident, codeLimit) bytes at
// file[codeLimit:]; everything hashed lies strictly below codeLimit, so the hashes
// do not depend on the signature bytes themselves. execSegLimit is the __TEXT
// segment's file size.
func buildSignature(file []byte, codeLimit uint64, ident string, execSegLimit uint64) []byte {
	nslots := codeSlotCount(codeLimit)
	identBytes := append([]byte(ident), 0)
	hashOffset := codeDirectoryHeaderLen + len(identBytes) // no special slots
	cdLen := hashOffset + int(nslots)*csHashSizeSHA256

	cd := make([]byte, cdLen)
	be := binary.BigEndian
	be.PutUint32(cd[0:], csMagicCodeDirectory)
	be.PutUint32(cd[4:], uint32(cdLen))
	be.PutUint32(cd[8:], cdVersionExecSeg)
	be.PutUint32(cd[12:], csAdhoc)
	be.PutUint32(cd[16:], uint32(hashOffset))
	be.PutUint32(cd[20:], codeDirectoryHeaderLen) // identOffset
	be.PutUint32(cd[24:], 0)                      // nSpecialSlots
	be.PutUint32(cd[28:], nslots)                 // nCodeSlots
	be.PutUint32(cd[32:], uint32(codeLimit))      // codeLimit
	cd[36] = csHashSizeSHA256                     // hashSize
	cd[37] = csHashTypeSHA256                     // hashType
	cd[38] = 0                                    // platform
	cd[39] = csPageSizeLog2                       // pageSize (log2)
	be.PutUint32(cd[40:], 0)                      // spare2
	be.PutUint32(cd[44:], 0)                      // scatterOffset (v0x20100)
	be.PutUint32(cd[48:], 0)                      // teamOffset (v0x20200)
	be.PutUint32(cd[52:], 0)                      // spare3 (v0x20300)
	be.PutUint64(cd[56:], 0)                      // codeLimit64
	be.PutUint64(cd[64:], 0)                      // execSegBase
	be.PutUint64(cd[72:], execSegLimit)           // execSegLimit
	be.PutUint64(cd[80:], csExecSegMainBinary)    // execSegFlags

	copy(cd[codeDirectoryHeaderLen:], identBytes)

	// One SHA-256 per 4 KiB page of file[:codeLimit].
	for i := uint32(0); i < nslots; i++ {
		start := uint64(i) * csPageSize
		end := start + csPageSize
		if end > codeLimit {
			end = codeLimit
		}
		sum := sha256.Sum256(file[start:end])
		copy(cd[hashOffset+int(i)*csHashSizeSHA256:], sum[:])
	}

	// Wrap the CodeDirectory in an embedded-signature SuperBlob with one index.
	const superHeader = 12 + 8
	sig := make([]byte, superHeader+cdLen)
	be.PutUint32(sig[0:], csMagicEmbeddedSignature)
	be.PutUint32(sig[4:], uint32(len(sig)))
	be.PutUint32(sig[8:], 1) // blob count
	be.PutUint32(sig[12:], csSlotCodeDirectory)
	be.PutUint32(sig[16:], superHeader) // offset of the CodeDirectory
	copy(sig[superHeader:], cd)
	return sig
}
