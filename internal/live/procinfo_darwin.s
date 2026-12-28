//go:build darwin && (arm64 || amd64)

#include "textflag.h"

TEXT libc_proc_info_trampoline<>(SB),NOSPLIT,$0-0
	JMP	libc_proc_info(SB)
GLOBL	·libc_proc_info_trampoline_addr(SB), RODATA, $8
DATA	·libc_proc_info_trampoline_addr(SB)/8, $libc_proc_info_trampoline<>(SB)
