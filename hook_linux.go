//go:build linux

package main

import (
	"fmt"
	"path/filepath"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const sizeofInputEvent = 24

const KEY_MAX = 0x2ff

func eviocgbit(ev, size int) uintptr {
	return uintptr(2<<30) | uintptr('E'<<8) | uintptr(0x20+ev) | uintptr(size<<16)
}

type inputEvent struct {
	Sec   int64
	Usec  int64
	Type  uint16
	Code  uint16
	Value int32
}

type deviceInfo struct {
	fd        int
	isGamepad bool
	path      string
	name      string
}

var (
	devices    []deviceInfo
	epollFd    int
	hookDone   chan struct{}
	hookStop   chan struct{}
	keyHandler func(vkCode uint32, flags uint32, wParam uintptr)
	hookMu     sync.Mutex
)

func isGamepadFD(fd int) bool {
	for _, d := range devices {
		if d.fd == fd {
			return d.isGamepad
		}
	}
	return false
}

func startHook(handler func(vkCode uint32, flags uint32, wParam uintptr)) error {
	// Stop any previous hook before taking hookMu: stopHook acquires the same
	// lock, so calling it while holding it would deadlock.
	hookMu.Lock()
	running := epollFd > 0
	hookMu.Unlock()
	if running {
		stopHook()
	}

	hookMu.Lock()
	defer hookMu.Unlock()

	matches, err := filepath.Glob("/dev/input/event*")
	if err != nil || len(matches) == 0 {
		return fmt.Errorf("evdev: no input devices at /dev/input/event*")
	}

	epfd, err := unix.EpollCreate1(0)
	if err != nil {
		return fmt.Errorf("evdev: epoll_create1: %w", err)
	}

	devs := scanDevices(epfd, nil)
	if len(devs) == 0 {
		unix.Close(epfd)
		return fmt.Errorf("evdev: no input devices found (user in 'input' group?)")
	}

	epollFd = epfd
	devices = devs
	keyHandler = handler
	initGamepadStates()

	gamepads := 0
	for _, d := range devs {
		if d.isGamepad {
			gamepads++
		}
	}
	hostLog(0, "keylistener: %d input device(s) opened, %d gamepad(s)", len(devs), gamepads)

	done := make(chan struct{})
	stop := make(chan struct{})
	hookDone = done
	hookStop = stop
	go eventLoop(done, stop)
	return nil
}

func stopHook() {
	// Signal the loop and wait WITHOUT holding hookMu: eventLoop takes that
	// same lock to read keyHandler, so holding it here would deadlock.
	hookMu.Lock()
	stop := hookStop
	done := hookDone
	hookStop = nil
	hookDone = nil
	hookMu.Unlock()

	if stop != nil {
		close(stop)
	}
	if done != nil {
		<-done
	}

	hookMu.Lock()
	if epollFd > 0 {
		unix.Close(epollFd)
		epollFd = 0
	}
	for _, d := range devices {
		unix.Close(d.fd)
	}
	devices = nil
	keyHandler = nil
	clearGamepadStates()
	hookMu.Unlock()
}

// scanDevices opens any /dev/input/event* nodes that are not already in
// existing and adds them to epollFd. It is called at startup and periodically
// by eventLoop so controllers/keyboards connected after the plugin started are
// picked up (Steam creates its virtual gamepad this way).
func scanDevices(epollFd int, existing []deviceInfo) []deviceInfo {
	matches, err := filepath.Glob("/dev/input/event*")
	if err != nil {
		return existing
	}

	known := make(map[string]struct{}, len(existing))
	for _, d := range existing {
		known[d.path] = struct{}{}
	}

	for _, path := range matches {
		if _, ok := known[path]; ok {
			continue
		}

		fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK, 0)
		if err != nil {
			continue
		}
		isKB := isKeyboard(fd)
		isGP := isGamepad(fd)
		if !isKB && !isGP {
			unix.Close(fd)
			continue
		}
		ev := unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(fd)}
		if err := unix.EpollCtl(epollFd, unix.EPOLL_CTL_ADD, fd, &ev); err != nil {
			unix.Close(fd)
			continue
		}

		name := deviceName(fd)
		kind := "keyboard"
		switch {
		case isKB && isGP:
			kind = "keyboard+gamepad"
		case isGP:
			kind = "gamepad"
		}
		hostLog(0, "keylistener: opened %s (%s) as %s", path, name, kind)

		existing = append(existing, deviceInfo{
			fd:        fd,
			isGamepad: isGP,
			path:      path,
			name:      name,
		})
	}

	return existing
}

// deviceName returns the EVIOCGNAME string for an evdev fd.
func deviceName(fd int) string {
	var buf [256]byte
	cmd := uintptr(2<<30) | uintptr('E'<<8) | uintptr(0x06) | uintptr(len(buf)<<16)
	if _, _, err := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), cmd, uintptr(unsafe.Pointer(&buf[0]))); err != 0 {
		return "unknown"
	}
	end := 0
	for end < len(buf) && buf[end] != 0 {
		end++
	}
	return string(buf[:end])
}

func removeDevice(fd int) {
	found := false
	for i := range devices {
		if devices[i].fd == fd {
			devices = append(devices[:i], devices[i+1:]...)
			found = true
			break
		}
	}
	if !found {
		return
	}

	unix.EpollCtl(epollFd, unix.EPOLL_CTL_DEL, fd, nil)
	unix.Close(fd)

	gpStatesMu.Lock()
	if gpStates != nil {
		delete(gpStates, fd)
	}
	gpStatesMu.Unlock()

	hostLog(0, "keylistener: device removed (fd %d)", fd)
}

func isKeyboard(fd int) bool {
	var evBits [(unix.EV_CNT + 63) / 64]uint64
	cmd := eviocgbit(0, len(evBits)*8)
	if _, _, err := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), cmd, uintptr(unsafe.Pointer(&evBits))); err != 0 {
		return false
	}
	if evBits[unix.EV_KEY/64]&(1<<(unix.EV_KEY%64)) == 0 {
		return false
	}

	var keyBits [(KEY_MAX + 63) / 64]uint64
	cmd = eviocgbit(unix.EV_KEY, len(keyBits)*8)
	if _, _, err := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), cmd, uintptr(unsafe.Pointer(&keyBits))); err != 0 {
		return false
	}
	const keyQ = 16
	const keyA = 30
	if keyBits[keyQ/64]&(1<<(keyQ%64)) != 0 {
		return true
	}
	return keyBits[keyA/64]&(1<<(keyA%64)) != 0
}

func eventLoop(done chan struct{}, stop <-chan struct{}) {
	defer close(done)

	events := make([]unix.EpollEvent, 16)
	lastScan := time.Now()

	for {
		select {
		case <-stop:
			return
		default:
		}

		// Pick up devices that appeared after plugin_start (Steam's virtual
		// gamepad, Bluetooth controllers, etc.).
		if time.Since(lastScan) >= time.Second {
			devices = scanDevices(epollFd, devices)
			lastScan = time.Now()
		}

		// Closing an epoll fd does not wake up a blocked epoll_wait, so use a
		// short timeout and check the stop channel between waits.
		n, err := unix.EpollWait(epollFd, events, 250)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			return
		}
		if n == 0 {
			continue
		}
		for i := 0; i < n; i++ {
			fd := int(events[i].Fd)
			if events[i].Events&(unix.EPOLLHUP|unix.EPOLLERR) != 0 {
				removeDevice(fd)
				continue
			}
			var ev inputEvent
			buf := (*(*[sizeofInputEvent]byte)(unsafe.Pointer(&ev)))[:]
			for {
				m, err := unix.Read(fd, buf)
				if err != nil || m < sizeofInputEvent {
					if err == unix.ENODEV {
						removeDevice(fd)
					}
					break
				}

				switch ev.Type {
				case 0x01: // EV_KEY
					if ev.Value == 2 {
						continue
					}
					if isGamepadCode(ev.Code) {
						updateGamepadButton(fd, ev.Code, ev.Value)
						continue
					}
					updateModifiers(ev.Code, ev.Value)

					hookMu.Lock()
					h := keyHandler
					hookMu.Unlock()

					if h != nil {
						h(uint32(ev.Code), 0, uintptr(ev.Value))
					}

				case 0x03: // EV_ABS
					updateGamepadAxis(fd, ev.Code, ev.Value)

				case 0x00: // EV_SYN
					if isGamepadFD(fd) {
						emitGamepadIfChanged(fd)
					}

				default:
				}
			}
		}
	}
}
