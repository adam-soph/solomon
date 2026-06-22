package arm64

// This file is the assembler: each function encodes one AArch64 instruction into
// its 32-bit little-endian machine word. Encodings follow the Arm Architecture
// Reference Manual (A64). Immediates that depend on final addresses (ADRP page,
// ADD/LDR low-12, B/BL displacement) are emitted as zero here and patched later
// by the macho relocation pass.

func b2i(b bool) uint32 {
	if b {
		return 1
	}
	return 0
}

// ---- moves of wide immediates ----

// encMovz: MOVZ Rd, #imm16, LSL #(shift) — Rd = imm16 << shift, rest zeroed.
func encMovz(sf bool, rd Reg, imm16 uint32, shift uint) uint32 {
	hw := uint32(shift / 16)
	return 0x52800000 | (b2i(sf) << 31) | (hw << 21) | ((imm16 & 0xffff) << 5) | uint32(rd)
}

// encMovk: MOVK Rd, #imm16, LSL #(shift) — set 16 bits, keep the rest.
func encMovk(sf bool, rd Reg, imm16 uint32, shift uint) uint32 {
	hw := uint32(shift / 16)
	return 0x72800000 | (b2i(sf) << 31) | (hw << 21) | ((imm16 & 0xffff) << 5) | uint32(rd)
}

// encMovn: MOVN Rd, #imm16, LSL #(shift) — Rd = ^(imm16 << shift).
func encMovn(sf bool, rd Reg, imm16 uint32, shift uint) uint32 {
	hw := uint32(shift / 16)
	return 0x12800000 | (b2i(sf) << 31) | (hw << 21) | ((imm16 & 0xffff) << 5) | uint32(rd)
}

// ---- add/sub immediate ----

// encAddImm: ADD Rd, Rn, #imm12 (no shift). Rn==SP is allowed.
func encAddImm(sf bool, rd, rn Reg, imm12 uint32) uint32 { return encAddImmS(sf, rd, rn, imm12, false) }

// encSubImm: SUB Rd, Rn, #imm12 (no shift).
func encSubImm(sf bool, rd, rn Reg, imm12 uint32) uint32 { return encSubImmS(sf, rd, rn, imm12, false) }

// encAddImmS/encSubImmS optionally shift the 12-bit immediate left by 12, which
// (combined with a second instruction for the low bits) reaches large frame
// sizes without a scratch register.
func encAddImmS(sf bool, rd, rn Reg, imm12 uint32, lsl12 bool) uint32 {
	return 0x11000000 | (b2i(sf) << 31) | (b2i(lsl12) << 22) | ((imm12 & 0xfff) << 10) | (uint32(rn) << 5) | uint32(rd)
}
func encSubImmS(sf bool, rd, rn Reg, imm12 uint32, lsl12 bool) uint32 {
	return 0x51000000 | (b2i(sf) << 31) | (b2i(lsl12) << 22) | ((imm12 & 0xfff) << 10) | (uint32(rn) << 5) | uint32(rd)
}

// ---- pc-relative address ----

// encAdrp: ADRP Rd, #0 — page address; the 21-bit page delta is relocated in.
func encAdrp(rd Reg) uint32 { return 0x90000000 | uint32(rd) }

// encAdr: ADR Rd, #0 — PC-relative byte address (±1 MiB); the 21-bit byte delta
// is patched in locally (used to take the address of a landing-pad block).
func encAdr(rd Reg) uint32 { return 0x10000000 | uint32(rd) }

// encAddRegLsl: ADD Rd, Rn, Rm, LSL #amount (64-bit), for indexing an array.
func encAddRegLsl(rd, rn, rm Reg, amount uint32) uint32 {
	return 0x8b000000 | (uint32(rm) << 16) | ((amount & 0x3f) << 10) | (uint32(rn) << 5) | uint32(rd)
}

// ---- loads and stores (unsigned scaled offset) ----

// encLdr64: LDR Xt, [Xn, #imm12*8].
func encLdr64(rt, rn Reg, imm12 uint32) uint32 {
	return 0xf9400000 | ((imm12 & 0xfff) << 10) | (uint32(rn) << 5) | uint32(rt)
}

// encStr64: STR Xt, [Xn, #imm12*8].
func encStr64(rt, rn Reg, imm12 uint32) uint32 {
	return 0xf9000000 | ((imm12 & 0xfff) << 10) | (uint32(rn) << 5) | uint32(rt)
}

// Width-specific loads and stores (unsigned scaled offset; imm12 is in elements).
// Loads extend into a 64-bit register per the IR's "load extends to 64 bits" rule.
func encLdrb(rt, rn Reg, imm12 uint32) uint32 {
	return 0x39400000 | ((imm12 & 0xfff) << 10) | (uint32(rn) << 5) | uint32(rt)
}
func encLdrsb64(rt, rn Reg, imm12 uint32) uint32 {
	return 0x39800000 | ((imm12 & 0xfff) << 10) | (uint32(rn) << 5) | uint32(rt)
}
func encLdrh(rt, rn Reg, imm12 uint32) uint32 {
	return 0x79400000 | ((imm12 & 0xfff) << 10) | (uint32(rn) << 5) | uint32(rt)
}
func encLdrsh64(rt, rn Reg, imm12 uint32) uint32 {
	return 0x79800000 | ((imm12 & 0xfff) << 10) | (uint32(rn) << 5) | uint32(rt)
}
func encLdrw(rt, rn Reg, imm12 uint32) uint32 {
	return 0xb9400000 | ((imm12 & 0xfff) << 10) | (uint32(rn) << 5) | uint32(rt)
}
func encLdrsw(rt, rn Reg, imm12 uint32) uint32 {
	return 0xb9800000 | ((imm12 & 0xfff) << 10) | (uint32(rn) << 5) | uint32(rt)
}
func encStrb(rt, rn Reg, imm12 uint32) uint32 {
	return 0x39000000 | ((imm12 & 0xfff) << 10) | (uint32(rn) << 5) | uint32(rt)
}
func encStrh(rt, rn Reg, imm12 uint32) uint32 {
	return 0x79000000 | ((imm12 & 0xfff) << 10) | (uint32(rn) << 5) | uint32(rt)
}
func encStrw(rt, rn Reg, imm12 uint32) uint32 {
	return 0xb9000000 | ((imm12 & 0xfff) << 10) | (uint32(rn) << 5) | uint32(rt)
}

// ---- branches and returns ----

// encBlr: BLR Xn — call through a register.
func encBlr(rn Reg) uint32 { return 0xd63f0000 | (uint32(rn) << 5) }

// encBr: BR Xn — indirect branch.
func encBr(rn Reg) uint32 { return 0xd61f0000 | (uint32(rn) << 5) }

// encRet: RET — return to LR (x30).
func encRet() uint32 { return 0xd65f03c0 }

// encBl: BL #0 — call to a label; the 26-bit displacement is relocated in.
func encBl() uint32 { return 0x94000000 }

// encB: B #0 — branch to a label; the 26-bit displacement is relocated in.
func encB() uint32 { return 0x14000000 }

// ---- 64-bit load/store pair, for the frame prologue/epilogue ----

// encStpPre: STP Rt, Rt2, [Rn, #imm]! (pre-index, 64-bit). imm is in bytes,
// must be a multiple of 8 in [-512, 504].
func encStpPre(rt, rt2, rn Reg, imm int32) uint32 {
	imm7 := uint32((imm / 8) & 0x7f)
	return 0xa9800000 | (imm7 << 15) | (uint32(rt2) << 10) | (uint32(rn) << 5) | uint32(rt)
}

// encLdpPost: LDP Rt, Rt2, [Rn], #imm (post-index, 64-bit).
func encLdpPost(rt, rt2, rn Reg, imm int32) uint32 {
	imm7 := uint32((imm / 8) & 0x7f)
	return 0xa8c00000 | (imm7 << 15) | (uint32(rt2) << 10) | (uint32(rn) << 5) | uint32(rt)
}

// ---- register-form data processing (shifted register, LSL #0) ----

func ddp3(base uint32, sf bool, rd, rn, rm Reg) uint32 {
	return base | (b2i(sf) << 31) | (uint32(rm) << 16) | (uint32(rn) << 5) | uint32(rd)
}

func encAddReg(sf bool, rd, rn, rm Reg) uint32  { return ddp3(0x0b000000, sf, rd, rn, rm) }
func encSubReg(sf bool, rd, rn, rm Reg) uint32  { return ddp3(0x4b000000, sf, rd, rn, rm) }
func encSubsReg(sf bool, rd, rn, rm Reg) uint32 { return ddp3(0x6b000000, sf, rd, rn, rm) }
func encAndReg(sf bool, rd, rn, rm Reg) uint32  { return ddp3(0x0a000000, sf, rd, rn, rm) }
func encOrrReg(sf bool, rd, rn, rm Reg) uint32  { return ddp3(0x2a000000, sf, rd, rn, rm) }
func encEorReg(sf bool, rd, rn, rm Reg) uint32  { return ddp3(0x4a000000, sf, rd, rn, rm) }
func encOrnReg(sf bool, rd, rn, rm Reg) uint32  { return ddp3(0x2a200000, sf, rd, rn, rm) }
func encLslv(sf bool, rd, rn, rm Reg) uint32    { return ddp3(0x1ac02000, sf, rd, rn, rm) }
func encLsrv(sf bool, rd, rn, rm Reg) uint32    { return ddp3(0x1ac02400, sf, rd, rn, rm) }
func encAsrv(sf bool, rd, rn, rm Reg) uint32    { return ddp3(0x1ac02800, sf, rd, rn, rm) }
func encSdiv(sf bool, rd, rn, rm Reg) uint32    { return ddp3(0x1ac00c00, sf, rd, rn, rm) }
func encUdiv(sf bool, rd, rn, rm Reg) uint32    { return ddp3(0x1ac00800, sf, rd, rn, rm) }

// encMul: MUL Rd, Rn, Rm  (= MADD Rd, Rn, Rm, XZR).
func encMul(sf bool, rd, rn, rm Reg) uint32 {
	return 0x1b000000 | (b2i(sf) << 31) | (uint32(rm) << 16) | (uint32(XZR) << 10) | (uint32(rn) << 5) | uint32(rd)
}

// encMsub: MSUB Rd, Rn, Rm, Ra  (= Ra - Rn*Rm), used to compute remainder.
func encMsub(sf bool, rd, rn, rm, ra Reg) uint32 {
	return 0x1b008000 | (b2i(sf) << 31) | (uint32(rm) << 16) | (uint32(ra) << 10) | (uint32(rn) << 5) | uint32(rd)
}

// ---- sign/zero extension of a narrow value to 64 bits ----

// encSbfm/encUbfm with the canonical immr/imms for SXT*/UXT*.
func encSbfm(sf bool, n uint32, rd, rn Reg, immr, imms uint32) uint32 {
	return 0x13000000 | (b2i(sf) << 31) | (n << 22) | (immr << 16) | (imms << 10) | (uint32(rn) << 5) | uint32(rd)
}
func encUbfm(sf bool, n uint32, rd, rn Reg, immr, imms uint32) uint32 {
	return 0x53000000 | (b2i(sf) << 31) | (n << 22) | (immr << 16) | (imms << 10) | (uint32(rn) << 5) | uint32(rd)
}

func encSxtb(rd, rn Reg) uint32 { return encSbfm(true, 1, rd, rn, 0, 7) }
func encSxth(rd, rn Reg) uint32 { return encSbfm(true, 1, rd, rn, 0, 15) }
func encSxtw(rd, rn Reg) uint32 { return encSbfm(true, 1, rd, rn, 0, 31) }
func encUxtb(rd, rn Reg) uint32 { return encUbfm(false, 0, rd, rn, 0, 7) }
func encUxth(rd, rn Reg) uint32 { return encUbfm(false, 0, rd, rn, 0, 15) }

// ---- conditional select / set ----

// Condition codes.
const (
	condEQ = 0
	condNE = 1
	condHS = 2 // unsigned >=
	condLO = 3 // unsigned <
	condMI = 4 // negative (ordered < for floats)
	condHI = 8 // unsigned >
	condLS = 9 // unsigned <=
	condGE = 10
	condLT = 11
	condGT = 12
	condLE = 13
)

// encCset: CSET Rd, cond  (= CSINC Rd, XZR, XZR, invert(cond)). Sets Rd=1 if cond.
func encCset(sf bool, rd Reg, cond uint32) uint32 {
	inv := cond ^ 1
	return 0x1a800400 | (b2i(sf) << 31) | (uint32(XZR) << 16) | (inv << 12) | (uint32(XZR) << 5) | uint32(rd)
}

// encCsel: CSEL Rd, Rn, Rm, cond — Rd = cond ? Rn : Rm.
func encCsel(sf bool, rd, rn, rm Reg, cond uint32) uint32 {
	return 0x1a800000 | (b2i(sf) << 31) | (uint32(rm) << 16) | (cond << 12) | (uint32(rn) << 5) | uint32(rd)
}

// ---- conditional and compare branches (intra-function; patched locally) ----

// encBcond: B.cond #0 — the 19-bit displacement is patched in.
func encBcond(cond uint32) uint32 { return 0x54000000 | cond }

// encCbz/encCbnz: CBZ/CBNZ Rt, #0 — 19-bit displacement patched in.
func encCbz(sf bool, rt Reg) uint32  { return 0x34000000 | (b2i(sf) << 31) | uint32(rt) }
func encCbnz(sf bool, rt Reg) uint32 { return 0x35000000 | (b2i(sf) << 31) | uint32(rt) }

// ---- floating point (double precision) ----

// FP load/store (unsigned scaled offset; imm12 in 8-byte elements).
func encLdrD(dt, rn Reg, imm12 uint32) uint32 {
	return 0xfd400000 | ((imm12 & 0xfff) << 10) | (uint32(rn) << 5) | uint32(dt)
}
func encStrD(dt, rn Reg, imm12 uint32) uint32 {
	return 0xfd000000 | ((imm12 & 0xfff) << 10) | (uint32(rn) << 5) | uint32(dt)
}

// FMOV between a general register and a double register (raw bit move).
func encFmovToD(dd, xn Reg) uint32 { return 0x9e670000 | (uint32(xn) << 5) | uint32(dd) }
func encFmovToX(xd, dn Reg) uint32 { return 0x9e660000 | (uint32(dn) << 5) | uint32(xd) }

// Two-source double arithmetic.
func encFadd(dd, dn, dm Reg) uint32 {
	return 0x1e602800 | (uint32(dm) << 16) | (uint32(dn) << 5) | uint32(dd)
}
func encFsub(dd, dn, dm Reg) uint32 {
	return 0x1e603800 | (uint32(dm) << 16) | (uint32(dn) << 5) | uint32(dd)
}
func encFmul(dd, dn, dm Reg) uint32 {
	return 0x1e600800 | (uint32(dm) << 16) | (uint32(dn) << 5) | uint32(dd)
}
func encFdiv(dd, dn, dm Reg) uint32 {
	return 0x1e601800 | (uint32(dm) << 16) | (uint32(dn) << 5) | uint32(dd)
}
func encFneg(dd, dn Reg) uint32  { return 0x1e614000 | (uint32(dn) << 5) | uint32(dd) }
func encFmovD(dd, dn Reg) uint32 { return 0x1e604000 | (uint32(dn) << 5) | uint32(dd) } // FMOV Dd, Dn

// FCMP Dn, Dm — sets NZCV for a conditional select/branch.
func encFcmp(dn, dm Reg) uint32 { return 0x1e602000 | (uint32(dm) << 16) | (uint32(dn) << 5) }

// Conversions between double and 64-bit integer.
// Population count via the SIMD unit: CNT counts bits per byte lane, ADDV sums
// the lanes. Used for the 64-bit popcount idiom.
func encCnt8b(vd, vn Reg) uint32 { return 0x0e205800 | (uint32(vn) << 5) | uint32(vd) }
func encAddvB(vd, vn Reg) uint32 { return 0x0e31b800 | (uint32(vn) << 5) | uint32(vd) }

func encScvtf(dd, xn Reg) uint32  { return 0x9e620000 | (uint32(xn) << 5) | uint32(dd) } // signed int -> double
func encUcvtf(dd, xn Reg) uint32  { return 0x9e630000 | (uint32(xn) << 5) | uint32(dd) } // unsigned int -> double
func encFcvtzs(xd, dn Reg) uint32 { return 0x9e780000 | (uint32(dn) << 5) | uint32(xd) } // double -> signed int (toward zero)
func encFcvtzu(xd, dn Reg) uint32 { return 0x9e790000 | (uint32(dn) << 5) | uint32(xd) } // double -> unsigned int

// patch helpers for locally-resolved branch displacements (in instructions).
func setImm19(word uint32, imm19 int32) uint32 {
	word &^= 0x7ffff << 5
	return word | ((uint32(imm19) & 0x7ffff) << 5)
}
func setImm26(word uint32, imm26 int32) uint32 {
	word &^= 0x3ffffff
	return word | (uint32(imm26) & 0x3ffffff)
}
