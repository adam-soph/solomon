// hello.HC — a small tour of HolyC for checking the Zed highlighting.
//
// HolyC has no special entry point and no argc/argv parameters: a file's
// top-level statements run top to bottom, and a bare string statement even
// prints itself. The standard library (Print, MAlloc, …) is always resident, so
// nothing here is #included. If you define a Main, nothing calls it for you —
// you call it yourself, and a no-argument function can be called without parens.

#define GREETING "Hello, HolyC!"

public class CPoint {
  I64 x;
  I64 y;
  U8 *label;
};

// Sum 0..n-1, the classic loop.
I64 SumTo(I64 n)
{
  I64 total = 0, i;
  for (i = 0; i < n; i++)
    total += i;
  return total;
}

U0 Main
{
  CPoint *p = MAlloc(sizeof(CPoint));
  p->x = 0x10;
  p->y = -3;
  p->label = GREETING;

  I64 best = p->y;
  if (p->x > best)
    best = p->x;

  switch (best) {
    case 0 ... 15:
      Print("small %d\n", best);
      break;
    default:
      Print("%s (%d, %d)\n", p->label, p->x, p->y);
  }

  try {
    if (best < 0)
      throw 'ERR';
  } catch {
    Print("caught %d\n", Fs->except_ch);
  }

  Print("sum 0..9 = %d\n", SumTo(10));
  Free(p);
}

// No implicit entry point — call Main ourselves (no args ⇒ no parens needed).
Main;
