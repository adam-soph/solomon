// Host/File.HC — file-descriptor I/O and filesystem mutation on the host OS.
//
// The Host/ tree is NOT TempleOS-native: it is this compiler's real-OS target
// layer (TempleOS is a single-address-space machine with no POSIX fds). These are
// compiler intrinsics — the prototypes put them in scope for the type-checker, and
// each call lowers directly to an IR op (PrimInst). Part of the always-resident
// prelude (see Lib.HC).

public I64 Open(U8 *path, I64 flags, I64 mode); // a file fd, or -errno
public I64 LSeek(I64 fd, I64 off, I64 whence);
public I64 Read(I64 fd, U8 *buf, I64 n);
public I64 Write(I64 fd, U8 *buf, I64 n);
public I64 Close(I64 fd);

public I64 Remove(U8 *path);
public I64 Rename(U8 *oldpath, U8 *newpath);
public I64 Mkdir(U8 *path, I64 mode);
public I64 Chdir(U8 *path);
public I64 Getcwd(U8 *buf, I64 size);
