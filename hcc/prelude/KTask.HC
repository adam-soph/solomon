// KTask.HC — the task / exception context. KTask is the analog of TempleOS's
// CTask (reachable as Fs): the try/throw/catch machinery and the backends read its
// fields. Part of the always-resident prelude (see Lib.HC).

public class KTask {
  U8  *self;         // self-pointer (the TLS slot stores &KTask)
  I64  except_ch;    // the value passed to throw, readable inside catch
  I64  catch_except; // 1 while handling an exception, else 0
  U8  *exc_top;      // top of this thread's try/catch handler-frame chain
};
