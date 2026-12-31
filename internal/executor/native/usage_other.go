//go:build !darwin && !linux

package native

func newProcTable() procTable { return nil }

func machineMemory() int64 { return 0 }
