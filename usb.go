package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Linux amd64 usbdevice_fs.h ioctl numbers
const (
	usbdevfsControl          = 0xc0185500
	usbdevfsBulk             = 0xc0185502
	usbdevfsSetInterface     = 0x80085504
	usbdevfsSubmitURB        = 0x8038550a
	usbdevfsDiscardURB       = 0x0000550b
	usbdevfsReapURBNDelay    = 0x4008550d
	usbdevfsClaimInterface   = 0x8004550f
	usbdevfsReleaseInterface = 0x80045510

	urbTypeISO     = 0
	urbFlagISOASAP = 0x02

	scoISOPackets = 12
	scoISOPktSize = 17
)

type usbfsSetInterface struct {
	iface      uint32
	altsetting uint32
}

type usbfsISOPacketDesc struct {
	length       uint32
	actualLength uint32
	status       uint32
}

type usbfsISOUrb struct {
	urbType         uint8
	endpoint        uint8
	pad0            [2]byte
	status          int32
	flags           uint32
	pad1            [4]byte
	buffer          unsafe.Pointer
	bufferLength    int32
	actualLength    int32
	startFrame      int32
	numberOfPackets int32
	errorCount      int32
	signr           uint32
	userContext     unsafe.Pointer
	isoFrameDesc    [scoISOPackets]usbfsISOPacketDesc
}

type usbfsCtrlTransfer struct {
	requestType uint8
	request     uint8
	value       uint16
	index       uint16
	length      uint16
	timeout     uint32
	data        unsafe.Pointer
}

type usbfsBulkTransfer struct {
	ep      uint32
	length  uint32
	timeout uint32
	data    unsafe.Pointer
}

func ioctl(fd uintptr, req uintptr, arg unsafe.Pointer) (int, error) {
	r, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg))
	if errno != 0 {
		return int(r), errno
	}
	return int(r), nil
}

func findUSBDevice(vid, pid string) (int, int, error) {
	entries, err := os.ReadDir("/sys/bus/usb/devices")
	if err != nil {
		return 0, 0, err
	}
	vid = strings.ToLower(strings.TrimSpace(vid))
	pid = strings.ToLower(strings.TrimSpace(pid))
	for _, e := range entries {
		base := filepath.Join("/sys/bus/usb/devices", e.Name())
		v, err1 := os.ReadFile(filepath.Join(base, "idVendor"))
		p, err2 := os.ReadFile(filepath.Join(base, "idProduct"))
		if err1 != nil || err2 != nil {
			continue
		}
		if strings.ToLower(strings.TrimSpace(string(v))) == vid &&
			strings.ToLower(strings.TrimSpace(string(p))) == pid {
			bRaw, errB := os.ReadFile(filepath.Join(base, "busnum"))
			dRaw, errD := os.ReadFile(filepath.Join(base, "devnum"))
			if errB != nil || errD != nil {
				continue
			}
			bus, _ := strconv.Atoi(strings.TrimSpace(string(bRaw)))
			dev, _ := strconv.Atoi(strings.TrimSpace(string(dRaw)))
			if bus > 0 && dev > 0 {
				return bus, dev, nil
			}
		}
	}
	return 0, 0, fmt.Errorf("USB device %s:%s not found in /sys/bus/usb/devices", vid, pid)
}

func isTimeoutErr(err error) bool {
	return err == syscall.ETIMEDOUT || err == syscall.EAGAIN || err == syscall.EINTR
}

type USBTransport struct {
	file    *os.File
	devPath string
	cmdMu   sync.Mutex
	aclMu   sync.Mutex
}

func OpenUSBTransport(vid, pid string) (*USBTransport, error) {
	bus, dev, err := findUSBDevice(vid, pid)
	if err != nil {
		return nil, err
	}
	devPath := fmt.Sprintf("/dev/bus/usb/%03d/%03d", bus, dev)
	f, err := os.OpenFile(devPath, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", devPath, err)
	}
	iface := uint32(0)
	if _, err := ioctl(f.Fd(), usbdevfsClaimInterface, unsafe.Pointer(&iface)); err != nil {
		f.Close()
		return nil, fmt.Errorf("claim interface 0 on %s: %w", devPath, err)
	}
	return &USBTransport{file: f, devPath: devPath}, nil
}

func (u *USBTransport) Close() {
	iface := uint32(0)
	_, _ = ioctl(u.file.Fd(), usbdevfsReleaseInterface, unsafe.Pointer(&iface))
	_ = u.file.Close()
}

func (u *USBTransport) SendCommand(opcode uint16, params []byte) error {
	if len(params) > 255 {
		return fmt.Errorf("HCI command 0x%04x params too long: %d", opcode, len(params))
	}
	cmd := make([]byte, 3+len(params))
	cmd[0] = byte(opcode & 0xff)
	cmd[1] = byte(opcode >> 8)
	cmd[2] = byte(len(params))
	copy(cmd[3:], params)

	u.cmdMu.Lock()
	defer u.cmdMu.Unlock()
	ctrl := usbfsCtrlTransfer{
		requestType: 0x20,
		request:     0x00,
		value:       0x0000,
		index:       0x0000,
		length:      uint16(len(cmd)),
		timeout:     1000,
		data:        unsafe.Pointer(&cmd[0]),
	}
	_, err := ioctl(u.file.Fd(), usbdevfsControl, unsafe.Pointer(&ctrl))
	return err
}

func (u *USBTransport) SendACL(pkt []byte) error {
	u.aclMu.Lock()
	defer u.aclMu.Unlock()
	xfer := usbfsBulkTransfer{
		ep:      0x02,
		length:  uint32(len(pkt)),
		timeout: 1000,
		data:    unsafe.Pointer(&pkt[0]),
	}
	_, err := ioctl(u.file.Fd(), usbdevfsBulk, unsafe.Pointer(&xfer))
	return err
}

func (u *USBTransport) ReadEvents(stopCh <-chan struct{}, onEvent func([]byte), onErr func(error)) {
	buf := make([]byte, 260)
	var acc []byte
	for {
		select {
		case <-stopCh:
			return
		default:
		}
		xfer := usbfsBulkTransfer{
			ep:      0x81,
			length:  uint32(len(buf)),
			timeout: 500,
			data:    unsafe.Pointer(&buf[0]),
		}
		n, err := ioctl(u.file.Fd(), usbdevfsBulk, unsafe.Pointer(&xfer))
		if err != nil {
			if isTimeoutErr(err) {
				continue
			}
			log.Printf("[USB] EVT read error: %v", err)
			if onErr != nil {
				onErr(err)
			}
			return
		}
		if n <= 0 {
			continue
		}
		acc = append(acc, buf[:n]...)
		for len(acc) >= 2 {
			total := 2 + int(acc[1])
			if len(acc) < total {
				break
			}
			pkt := make([]byte, total)
			copy(pkt, acc[:total])
			acc = acc[total:]
			onEvent(pkt)
		}
	}
}

func (u *USBTransport) ReadACL(stopCh <-chan struct{}, onACL func([]byte), onErr func(error)) {
	buf := make([]byte, 4096)
	var acc []byte
	for {
		select {
		case <-stopCh:
			return
		default:
		}
		xfer := usbfsBulkTransfer{
			ep:      0x82,
			length:  uint32(len(buf)),
			timeout: 500,
			data:    unsafe.Pointer(&buf[0]),
		}
		n, err := ioctl(u.file.Fd(), usbdevfsBulk, unsafe.Pointer(&xfer))
		if err != nil {
			if isTimeoutErr(err) {
				continue
			}
			log.Printf("[USB] ACL read error: %v", err)
			if onErr != nil {
				onErr(err)
			}
			return
		}
		if n <= 0 {
			continue
		}
		acc = append(acc, buf[:n]...)
		for len(acc) >= 4 {
			dataLen := int(acc[2]) | (int(acc[3]) << 8)
			total := 4 + dataLen
			if len(acc) < total {
				break
			}
			pkt := make([]byte, total)
			copy(pkt, acc[:total])
			acc = acc[total:]
			onACL(pkt)
		}
	}
}

type scoURBSlot struct {
	urb *usbfsISOUrb
	buf []byte
}

type SCOSession struct {
	fd       uintptr
	mmapMem  []byte
	inSlots  []*scoURBSlot
	outSlots []*scoURBSlot
	freeOut  chan *scoURBSlot
	stopCh   chan struct{}
	doneCh    chan struct{}
	onData    func([]byte)
	closeMu   sync.Mutex
	closed    bool
	rxURBs    uint64
	rxISOZero uint64
	rxISOErrs uint64
	txDrops   uint64
	loggedRX  bool
}

func (u *USBTransport) StartSCO(onData func([]byte)) (*SCOSession, error) {
	fd := u.file.Fd()
	iface := uint32(1)
	if _, err := ioctl(fd, usbdevfsClaimInterface, unsafe.Pointer(&iface)); err != nil {
		return nil, fmt.Errorf("claim interface 1 (SCO): %w", err)
	}
	setAlt := usbfsSetInterface{iface: 1, altsetting: 2}
	if _, err := ioctl(fd, usbdevfsSetInterface, unsafe.Pointer(&setAlt)); err != nil {
		_, _ = ioctl(fd, usbdevfsReleaseInterface, unsafe.Pointer(&iface))
		return nil, fmt.Errorf("set interface 1 altsetting 2: %w", err)
	}

	const numIn = 4
	const numOut = 8
	const stride = 512
	memSize := (numIn + numOut) * stride
	mem, err := syscall.Mmap(-1, 0, memSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANONYMOUS)
	if err != nil {
		setAlt0 := usbfsSetInterface{iface: 1, altsetting: 0}
		_, _ = ioctl(fd, usbdevfsSetInterface, unsafe.Pointer(&setAlt0))
		_, _ = ioctl(fd, usbdevfsReleaseInterface, unsafe.Pointer(&iface))
		return nil, fmt.Errorf("mmap SCO URBs: %w", err)
	}

	s := &SCOSession{
		fd:      fd,
		mmapMem: mem,
		freeOut: make(chan *scoURBSlot, numOut),
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
		onData:  onData,
	}

	makeSlot := func(idx int) *scoURBSlot {
		base := idx * stride
		urb := (*usbfsISOUrb)(unsafe.Pointer(&mem[base]))
		buf := mem[base+256 : base+256+scoISOPackets*scoISOPktSize]
		return &scoURBSlot{urb: urb, buf: buf}
	}

	for i := 0; i < numIn; i++ {
		sl := makeSlot(i)
		s.initINSlot(sl)
		if _, err := ioctl(fd, usbdevfsSubmitURB, unsafe.Pointer(sl.urb)); err != nil {
			s.Close()
			return nil, fmt.Errorf("submit SCO IN URB %d: %w", i, err)
		}
		s.inSlots = append(s.inSlots, sl)
	}
	for i := 0; i < numOut; i++ {
		sl := makeSlot(numIn + i)
		s.outSlots = append(s.outSlots, sl)
		s.freeOut <- sl
	}

	go s.reapLoop()
	log.Printf("[USB-SCO] Interface 1 altsetting=2 active (0x83/0x03 ISO %dB/ms)", scoISOPktSize)
	return s, nil
}

func (s *SCOSession) initINSlot(sl *scoURBSlot) {
	const inPackets = 4 // 4ms per URB for low downlink latency
	u := sl.urb
	*u = usbfsISOUrb{
		urbType:         urbTypeISO,
		endpoint:        0x83,
		flags:           urbFlagISOASAP,
		buffer:          unsafe.Pointer(&sl.buf[0]),
		bufferLength:    inPackets * scoISOPktSize,
		numberOfPackets: inPackets,
		userContext:     unsafe.Pointer(sl),
	}
	for i := 0; i < inPackets; i++ {
		u.isoFrameDesc[i].length = scoISOPktSize
	}
}

func (s *SCOSession) reapLoop() {
	defer close(s.doneCh)
	for {
		select {
		case <-s.stopCh:
			for _, sl := range s.inSlots {
				_, _ = ioctl(s.fd, usbdevfsDiscardURB, unsafe.Pointer(sl.urb))
			}
			for _, sl := range s.outSlots {
				_, _ = ioctl(s.fd, usbdevfsDiscardURB, unsafe.Pointer(sl.urb))
			}
			// Drain any reaped URBs briefly
			var ptr unsafe.Pointer
			for i := 0; i < 16; i++ {
				if _, err := ioctl(s.fd, usbdevfsReapURBNDelay, unsafe.Pointer(&ptr)); err != nil {
					break
				}
			}
			return
		default:
		}

		var reapedPtr unsafe.Pointer
		_, err := ioctl(s.fd, usbdevfsReapURBNDelay, unsafe.Pointer(&reapedPtr))
		if err != nil {
			if err == syscall.EAGAIN || err == syscall.EINTR {
				time.Sleep(500 * time.Microsecond)
				continue
			}
			log.Printf("[USB-SCO] ReapURB error: %v", err)
			return
		}
		if reapedPtr == nil {
			continue
		}
		urb := (*usbfsISOUrb)(reapedPtr)
		sl := (*scoURBSlot)(urb.userContext)
		if urb.endpoint == 0x83 {
			s.rxURBs++
			for i := 0; i < int(urb.numberOfPackets); i++ {
				d := urb.isoFrameDesc[i]
				if d.status != 0 {
					s.rxISOErrs++
					continue
				}
				if d.actualLength == 0 {
					s.rxISOZero++
					continue
				}
				off := i * scoISOPktSize
				end := off + int(d.actualLength)
				if end <= len(sl.buf) {
					if !s.loggedRX {
						s.loggedRX = true
						log.Printf("[USB-SCO] First RX ISO frame len=%d hex=%x", d.actualLength, sl.buf[off:end])
					}
					if s.onData != nil {
						pkt := make([]byte, d.actualLength)
						copy(pkt, sl.buf[off:end])
						s.onData(pkt)
					}
				}
			}
			select {
			case <-s.stopCh:
			default:
				s.initINSlot(sl)
				_, _ = ioctl(s.fd, usbdevfsSubmitURB, unsafe.Pointer(sl.urb))
			}
		} else if urb.endpoint == 0x03 {
			select {
			case s.freeOut <- sl:
			default:
			}
		}
	}
}

func (s *SCOSession) WriteSCO(pkt []byte) {
	if len(pkt) == 0 || len(pkt) > scoISOPackets*scoISOPktSize {
		return
	}
	s.closeMu.Lock()
	closed := s.closed
	s.closeMu.Unlock()
	if closed {
		return
	}

	var sl *scoURBSlot
	select {
	case sl = <-s.freeOut:
	default:
		s.txDrops++
		return // drop rather than stall audio thread
	}

	copy(sl.buf, pkt)
	nPkts := (len(pkt) + scoISOPktSize - 1) / scoISOPktSize
	u := sl.urb
	*u = usbfsISOUrb{
		urbType:         urbTypeISO,
		endpoint:        0x03,
		flags:           urbFlagISOASAP,
		buffer:          unsafe.Pointer(&sl.buf[0]),
		bufferLength:    int32(len(pkt)),
		numberOfPackets: int32(nPkts),
		userContext:     unsafe.Pointer(sl),
	}
	rem := len(pkt)
	for i := 0; i < nPkts; i++ {
		l := scoISOPktSize
		if rem < l {
			l = rem
		}
		u.isoFrameDesc[i].length = uint32(l)
		rem -= l
	}
	if _, err := ioctl(s.fd, usbdevfsSubmitURB, unsafe.Pointer(u)); err != nil {
		select {
		case s.freeOut <- sl:
		default:
		}
	}
}

func (s *SCOSession) Close() {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return
	}
	s.closed = true
	close(s.stopCh)
	s.closeMu.Unlock()

	<-s.doneCh

	setAlt0 := usbfsSetInterface{iface: 1, altsetting: 0}
	_, _ = ioctl(s.fd, usbdevfsSetInterface, unsafe.Pointer(&setAlt0))
	iface := uint32(1)
	_, _ = ioctl(s.fd, usbdevfsReleaseInterface, unsafe.Pointer(&iface))
	_ = syscall.Munmap(s.mmapMem)
	log.Printf("[USB-SCO] Interface 1 released")
}
