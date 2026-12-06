//go:build !windows

#include "textflag.h"

// pythago_mainthunk runs Py_RunMain for runMain (mainfork.go). runtime.cgocall enters it
// on the system stack (via asmcgocall) with R0 = mainFrame, under the C calling
// convention. It stores Py_RunMain's status in the frame, then compares getpid() with the
// pid in the frame: in a forked child it calls exit(status), which does not return, so
// the child never runs Go again.
TEXT pythago_mainthunk<>(SB),NOSPLIT|NOFRAME,$0
	SUB	$16, RSP
	MOVD	R30, 0(RSP)
	MOVD	R19, 8(RSP)
	MOVD	R0, R19
	MOVD	0(R19), R9
	BL	(R9)        // Py_RunMain()
	MOVD	R0, 72(R19) // ret
	MOVD	8(R19), R9
	BL	(R9)        // getpid()
	MOVD	16(R19), R1
	CMPW	R1, R0
	BEQ	parent
	MOVW	72(R19), R0
	MOVD	24(R19), R9
	BL	(R9)        // exit(status)
parent:
	MOVD	8(RSP), R19
	MOVD	0(RSP), R30
	ADD	$16, RSP
	RET

GLOBL ·mainthunk(SB), NOPTR|RODATA, $8
DATA ·mainthunk(SB)/8, $pythago_mainthunk<>(SB)
