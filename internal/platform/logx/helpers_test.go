package logx

import "log"

func stdPrintf(format string, args ...any) { log.Printf(format, args...) }

func logSetOutputStderr() { log.SetFlags(0) }
