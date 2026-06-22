// Host/Net.HC — host TCP sockets (no TempleOS analog). Compiler intrinsics; see
// Host/File.HC for the Host-layer and intrinsic conventions. Part of the
// always-resident prelude (see Lib.HC).

public I64 Socket(I64 domain, I64 kind, I64 proto); // a socket fd, or -errno
public I64 Connect(I64 fd, U8 *addr, I64 len);      // 0, or -errno
