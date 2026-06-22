package hcc

import (
	"embed"
	"io/fs"
)

// preludeFiles is the always-resident HolyC prelude — the predefined constants,
// KTask, the print core, and the compiler-intrinsic prototypes — split into
// files under prelude/ and assembled by prelude/Lib.HC's authored #include
// list. The front-end injects it via Preprocessor.InjectBuiltin, which resolves the
// prelude's own #includes against this embedded filesystem.
//
//go:embed prelude
var preludeFiles embed.FS

// preludeFS is preludeFiles rooted at the prelude/ directory, so the prelude's
// #include paths ("KConfig.HC", "Mem/MAllocFree.HC", …) resolve relative to it.
var preludeFS = must(fs.Sub(preludeFiles, "prelude"))

// preludeRoot is the prelude's boot file — the #include list InjectBuiltin starts
// from.
const preludeRoot = "Lib.HC"
