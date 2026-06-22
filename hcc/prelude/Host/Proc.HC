// Host/Proc.HC — host process control and identity. Compiler intrinsics; see
// Host/File.HC for the Host-layer and intrinsic conventions. Part of the
// always-resident prelude (see Lib.HC).

public U0  Exit(I64 code);
public U0  ExitRaw(I64 code); // exit without running AtExit handlers (C `_Exit`)
public I64 System(U8 *cmd);
public I64 Getpid();
public I64 Getppid();
public I64 Getuid();
public I64 Getgid();
