package native

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// What libproc's proc_listpids, proc_pidinfo and proc_pid_rusage ask the
// kernel with: one system call, by <sys/proc_info.h> and <sys/resource.h>.
// Asked directly because libproc is a C library and latem is built without cgo.
// Apple does not promise the call; a macOS that changed it would answer with an
// error or a size that is checked here, and jobs would go unmeasured.
const (
	sysProcInfo = 336

	callListPIDs  = 1
	callPIDInfo   = 2
	callPIDRusage = 9

	allPIDs      = 1 // PROC_ALL_PIDS
	pidTBSDInfo  = 3 // PROC_PIDTBSDINFO
	rusageInfoV2 = 2 // RUSAGE_INFO_V2

	bsdInfoSize  = 136 // struct proc_bsdinfo
	rusageV2Size = 160 // struct rusage_info_v2
)

func procInfo(call, pid, flavor int, buf []byte) (int, error) {
	n, _, errno := syscall.Syscall6(sysProcInfo, uintptr(call), uintptr(pid), uintptr(flavor), 0,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf))) // #nosec G103 -- buf outlives the call, which writes at most its length
	if errno != 0 {
		return 0, errno
	}
	return int(n), nil // #nosec G115 -- a byte count of at most len(buf)
}

type darwinProcs struct {
	// tick is how many of a process's units of CPU time are in a second.
	tick uint64
	pids []byte
}

func newProcTable() procTable {
	hz, err := syscall.SysctlUint32("hw.tbfrequency")
	if err != nil || hz == 0 {
		return nil
	}
	return &darwinProcs{tick: uint64(hz), pids: make([]byte, 4*4096)}
}

func (d *darwinProcs) holds() bool { return true }

// now is in microseconds since 1970, as a process's start is.
func (d *darwinProcs) now() int64 { return time.Now().UnixMicro() }

func (d *darwinProcs) list() ([]proc, error) {
	var n int
	for {
		var err error
		if n, err = procInfo(callListPIDs, allPIDs, 0, d.pids); err != nil {
			return nil, fmt.Errorf("native: listing processes: %w", err)
		}
		if n < len(d.pids) {
			break
		}
		d.pids = make([]byte, 2*len(d.pids)) // full, so there may be more
	}
	out := make([]proc, 0, n/4)
	var b [bsdInfoSize]byte
	for i := 0; i+4 <= n; i += 4 {
		pid := int(binary.LittleEndian.Uint32(d.pids[i:]))
		if got, err := procInfo(callPIDInfo, pid, pidTBSDInfo, b[:]); err != nil || got != len(b) {
			continue // it has ended, or it is another user's
		}
		name, _, _ := bytes.Cut(b[48:64], []byte{0})
		out = append(out, proc{
			pid:  pid,
			ppid: int(binary.LittleEndian.Uint32(b[16:])),
			pgid: int(binary.LittleEndian.Uint32(b[100:])),
			name: string(name),
			start: int64(binary.LittleEndian.Uint64(b[120:]))*1e6 + // #nosec G115 -- a time
				int64(binary.LittleEndian.Uint64(b[128:])), // #nosec G115 -- microseconds
		})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("native: no process of %d can be read", n/4)
	}
	return out, nil
}

// use reads a process's physical footprint, which is the figure Activity
// Monitor calls its memory: its own pages, compressed ones too, and no files.
func (d *darwinProcs) use(p proc) (procUse, bool) {
	var b [rusageV2Size]byte
	if _, err := procInfo(callPIDRusage, p.pid, rusageInfoV2, b[:]); err != nil {
		return procUse{}, false
	}
	field := func(i int) uint64 { return binary.LittleEndian.Uint64(b[16+8*i:]) } // after ri_uuid
	// ri_user_time, ri_system_time, and the same of the children waited for.
	ticks := field(0) + field(1) + field(10) + field(11)
	held := min(field(7), 1<<50) // ri_phys_footprint
	return procUse{
		cpu:  time.Duration(float64(ticks) / float64(d.tick) * float64(time.Second)),
		held: int64(held), // #nosec G115 -- bounded
	}, true
}

// machineMemory is the Mac's memory in bytes, or zero.
var machineMemory = sync.OnceValue(func() int64 {
	s, err := syscall.Sysctl("hw.memsize")
	if err != nil {
		return 0
	}
	// Eight raw bytes, of which Sysctl, which reads strings, drops a last zero.
	b := append([]byte(s), make([]byte, 8)...)
	return int64(min(binary.LittleEndian.Uint64(b), 1<<50)) // #nosec G115 -- bounded
})
