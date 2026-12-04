//go:build darwin && (amd64 || arm64)

#include "textflag.h"

TEXT ioctlTrampoline<>(SB),NOSPLIT,$0-0
	JMP windshare_networkstate_ioctl(SB)
GLOBL ·ioctlAddress(SB), RODATA, $8
DATA ·ioctlAddress(SB)/8, $ioctlTrampoline<>(SB)
