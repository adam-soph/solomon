package server

import (
	"net/url"
	"runtime"
	"strings"
)

// uriToPath turns a file:// document URI into a local filesystem path, or "" for a
// non-file URI (e.g. an untitled buffer). The path is only used as the base
// directory for relative #include resolution, so "" — which leaves the compiler's
// default of "." — is a safe fallback.
func uriToPath(uri string) string {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "file" {
		return ""
	}
	p := u.Path // url.Parse percent-decodes this
	// Windows drive paths arrive as /C:/foo; drop the leading slash.
	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	return p
}

// hostTriple maps the running platform to a target triple the compiler recognises,
// honouring a HOLYC_TARGET override. The triple only seeds predefined macros and
// include resolution for analysis; it does not pick a code-generation backend.
func hostTriple(override string) string {
	if override = strings.TrimSpace(override); override != "" {
		return override
	}
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "darwin/arm64":
		return "aarch64-apple-darwin"
	case "linux/amd64":
		return "x86_64-unknown-linux"
	case "linux/arm64":
		return "aarch64-unknown-linux"
	case "windows/amd64":
		return "x86_64-pc-windows"
	default:
		// A sensible, recognised default for anything else (e.g. darwin/amd64).
		return "aarch64-apple-darwin"
	}
}
