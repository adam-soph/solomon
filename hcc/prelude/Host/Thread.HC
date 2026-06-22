// Host/Thread.HC — host threads (the entry point is `I64 fn(I64 arg)`). Compiler
// intrinsics; see Host/File.HC for the Host-layer and intrinsic conventions. Part
// of the always-resident prelude (see Lib.HC).

public I64 Thread(I64 (*fn)(I64), I64 arg); // spawn fn(arg); returns a Join handle, or -1
public I64 Join(I64 handle);
public I64 ThreadYield();
public U0  ThreadExit(I64 ret);
public I64 ThreadDetach(I64 handle);
public I64 Gettid();
