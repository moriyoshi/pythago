//go:build !windows

#include "textflag.h"

// pythago_mainthunk runs Py_RunMain for runMain (mainfork.go). runtime.cgocall enters it
// on the system stack (via asmcgocall) with DI = mainFrame, under the C calling
// convention. It stores Py_RunMain's status in the frame, then compares getpid() with the
// pid in the frame: in a forked child it calls exit(status), which does not return, so
// the child never runs Go again.
TEXT pythago_mainthunk<>(SB),NOSPLIT|NOFRAME,$0
	// One push on top of the return address keeps SP 16-byte aligned for the calls.
	PUSHQ	BX
	MOVQ	DI, BX
	MOVQ	0(BX), R11
	XORL	AX, AX
	CALL	R11        // Py_RunMain()
	MOVQ	AX, 72(BX) // ret
	MOVQ	8(BX), R11
	XORL	AX, AX
	CALL	R11        // getpid()
	CMPL	AX, 16(BX)
	JEQ	parent
	MOVL	72(BX), DI
	MOVQ	24(BX), R11
	XORL	AX, AX
	CALL	R11        // exit(status)
parent:
	POPQ	BX
	RET

GLOBL ·mainthunk(SB), NOPTR|RODATA, $8
DATA ·mainthunk(SB)/8, $pythago_mainthunk<>(SB)
