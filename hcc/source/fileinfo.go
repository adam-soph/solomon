package source

import "strings"

type Fileinfo struct {
	// Dir holds the file's directory components (no filename). Two files share
	// visibility of non-public symbols iff their Dirs are equal.
	Dir []string
	// Name is the file's own name (empty for the top-level string source), for
	// diagnostics.
	Name string
}

func MakeFileInfo(dir []string, file string) Fileinfo {
	return Fileinfo{Dir: dir, Name: file}
}

func (fi Fileinfo) Equal(other Fileinfo) bool {
	if fi.Name != other.Name || len(fi.Dir) != len(other.Dir) {
		return false
	}
	for i := range fi.Dir {
		if fi.Dir[i] != other.Dir[i] {
			return false
		}
	}
	return true
}

func (fi Fileinfo) String() string {
	dir := strings.Join(fi.Dir, "/")
	switch {
	case dir == "" && fi.Name == "":
		return "<input>"
	case dir == "":
		return fi.Name
	case fi.Name == "":
		return dir
	default:
		return dir + "/" + fi.Name
	}
}
