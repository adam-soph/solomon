// KConfig.HC — compiler-predefined constants. Included first because macros must
// be in scope before anything is parsed (they are resolved by the preprocessor, so
// they cannot be supplied any later). The target macros (__HCC__/__APPLE__/…) are
// seeded separately by the preprocessor's WithTarget.

#define NULL  0
#define TRUE  1
#define FALSE 0
