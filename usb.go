package main

import (
	"errors"
	"fmt"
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

type usbAdapterCandidate struct {
	vid  string
	pid  string
	name string
}

var knownBTAdapters = []usbAdapterCandidate{
	{vid: "0a12", pid: "0001", name: "CSR8510 A10"},
	{vid: "2357", pid: "0604", name: "TP-Link UB500 / RTL8761BU"},
	{vid: "0bda", pid: "8771", name: "Realtek RTL8761B"},
	{vid: "0bda", pid: "a725", name: "Realtek RTL8761BU"},
	{vid: "0bda", pid: "877b", name: "Realtek RTL8761BU"},
	{vid: "0bda", pid: "877c", name: "Realtek RTL8761BU"},
	{vid: "0bda", pid: "b00c", name: "Realtek RTL8761B"},
	{vid: "0b05", pid: "190e", name: "ASUS USB-BT500 / RTL8761BU"},
	{vid: "7392", pid: "c611", name: "Edimax BT-8500 / RTL8761BU"},
	{vid: "2c0a", pid: "8761", name: "Realtek RTL8761B"},
}

type usbDeviceMatch struct {
	vid         string
	pid         string
	bus         int
	dev         int
	sysfsDir    string
	scoAltSizes map[uint8]uint16
}

// parseSCOAltSizes parses concatenated USB descriptors from sysfs
// (/sys/bus/usb/devices/<dev>/descriptors) and returns bAlternateSetting ->
// wMaxPacketSize for Interface 1 isochronous endpoints (0x03/0x83).
func parseSCOAltSizes(raw []byte) map[uint8]uint16 {
	alts := make(map[uint8]uint16)
	pos := 0
	inIface1 := false
	var curAlt uint8
	for pos+2 <= len(raw) {
		bLen := int(raw[pos])
		if bLen < 2 || pos+bLen > len(raw) {
			break
		}
		bType := raw[pos+1]
		switch bType {
		case 0x04: // Interface Descriptor
			if bLen >= 9 {
				ifaceNum := raw[pos+2]
				inIface1 = ifaceNum == 1
				curAlt = raw[pos+3]
			}
		case 0x05: // Endpoint Descriptor
			if inIface1 && bLen >= 7 {
				epAddr := raw[pos+2]
				epType := raw[pos+3] & 0x03
				if epType == 0x01 && (epAddr == 0x03 || epAddr == 0x83) {
					mps := uint16(raw[pos+4]) | (uint16(raw[pos+5]) << 8)
					mps &= 0x07ff
					if mps > alts[curAlt] {
						alts[curAlt] = mps
					}
				}
			}
		}
		pos += bLen
	}
	return alts
}

func readUSBTrimmed(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(string(b)))
}

var errNoUSBAdapter = errors.New("no supported USB Bluetooth adapter found")

func findUSBDevice(vid, pid string) (usbDeviceMatch, error) {
	entries, err := os.ReadDir("/sys/bus/usb/devices")
	if err != nil {
		return usbDeviceMatch{}, err
	}
	vid = strings.ToLower(strings.TrimSpace(vid))
	pid = strings.ToLower(strings.TrimSpace(pid))
	autoDetect := (vid == "" || vid == "auto") && (pid == "" || pid == "auto")

	type scannedDev struct {
		vid      string
		pid      string
		bus      int
		dev      int
		sysfsDir string
		bClass   string
		bSub     string
		bProto   string
	}
	var devs []scannedDev
	for _, e := range entries {
		base := filepath.Join("/sys/bus/usb/devices", e.Name())
		v := readUSBTrimmed(filepath.Join(base, "idVendor"))
		p := readUSBTrimmed(filepath.Join(base, "idProduct"))
		if v == "" || p == "" {
			continue
		}
		bRaw := readUSBTrimmed(filepath.Join(base, "busnum"))
		dRaw := readUSBTrimmed(filepath.Join(base, "devnum"))
		bus, _ := strconv.Atoi(bRaw)
		dev, _ := strconv.Atoi(dRaw)
		if bus <= 0 || dev <= 0 {
			continue
		}
		devs = append(devs, scannedDev{
			vid:      v,
			pid:      p,
			bus:      bus,
			dev:      dev,
			sysfsDir: base,
			bClass:   readUSBTrimmed(filepath.Join(base, "bDeviceClass")),
			bSub:     readUSBTrimmed(filepath.Join(base, "bDeviceSubClass")),
			bProto:   readUSBTrimmed(filepath.Join(base, "bDeviceProtocol")),
		})
	}

	buildMatch := func(d scannedDev) usbDeviceMatch {
		rawDesc, _ := os.ReadFile(filepath.Join(d.sysfsDir, "descriptors"))
		return usbDeviceMatch{
			vid:         d.vid,
			pid:         d.pid,
			bus:         d.bus,
			dev:         d.dev,
			sysfsDir:    d.sysfsDir,
			scoAltSizes: parseSCOAltSizes(rawDesc),
		}
	}

	if !autoDetect {
		for _, d := range devs {
			if (vid == "" || vid == "auto" || d.vid == vid) &&
				(pid == "" || pid == "auto" || d.pid == pid) {
				return buildMatch(d), nil
			}
		}
		return usbDeviceMatch{}, fmt.Errorf("%w: USB device %s:%s not found in /sys/bus/usb/devices", errNoUSBAdapter, vid, pid)
	}

	for _, known := range knownBTAdapters {
		for _, d := range devs {
			if d.vid == known.vid && d.pid == known.pid {
				return buildMatch(d), nil
			}
		}
	}
	for _, d := range devs {
		if d.bClass == "e0" && d.bSub == "01" && d.bProto == "01" {
			return buildMatch(d), nil
		}
	}
	return usbDeviceMatch{}, fmt.Errorf("%w in /sys/bus/usb/devices", errNoUSBAdapter)
}

func isTimeoutErr(err error) bool {
	return err == syscall.ETIMEDOUT || err == syscall.EAGAIN || err == syscall.EINTR
}

type USBTransport struct {
	file        *os.File
	devPath     string
	vid         string
	pid         string
	scoAltSizes map[uint8]uint16
	cmdMu       sync.Mutex
	aclMu       sync.Mutex
}

func OpenUSBTransport(vid, pid string) (*USBTransport, error) {
	m, err := findUSBDevice(vid, pid)
	if err != nil {
		return nil, err
	}
	devPath := fmt.Sprintf("/dev/bus/usb/%03d/%03d", m.bus, m.dev)
	f, err := os.OpenFile(devPath, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", devPath, err)
	}
	iface := uint32(0)
	if _, err := ioctl(f.Fd(), usbdevfsClaimInterface, unsafe.Pointer(&iface)); err != nil {
		f.Close()
		return nil, fmt.Errorf("claim interface 0 on %s: %w", devPath, err)
	}
	if len(m.scoAltSizes) > 0 {
		if mps, ok := m.scoAltSizes[2]; ok {
			logDebugf("[USB] Interface 1 SCO alt=2 wMaxPacketSize=%d", mps)
		} else {
			logWarnf("[USB] Warning: Interface 1 alt=2 not advertised in descriptors (alts=%v)", m.scoAltSizes)
		}
	}
	return &USBTransport{
		file:        f,
		devPath:     devPath,
		vid:         m.vid,
		pid:         m.pid,
		scoAltSizes: m.scoAltSizes,
	}, nil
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
			logErrorf("[USB] EVT read error: %v", err)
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
			logErrorf("[USB] ACL read error: %v", err)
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
	fd          uintptr
	alt         uint8
	pktSize     int
	mmapMem     []byte
	inSlots     []*scoURBSlot
	outSlots    []*scoURBSlot
	freeOut     chan *scoURBSlot
	stopCh      chan struct{}
	doneCh      chan struct{}
	onData      func([]byte)
	closeMu     sync.Mutex
	closed      bool
	rxURBs      uint64
	rxISOZero   uint64
	rxISOErrs   uint64
	txURBs      uint64
	txISOErrs   uint64
	txDrops     uint64
	loggedRX    bool
	loggedTX    bool
	loggedTXErr bool
}

func (s *SCOSession) RecommendedTXLen() int {
	// USB BT CVSD adapters frame each HCI SCO packet across 3 full ISO frames
	// (3 * wMaxPacketSize - 3 bytes header: 48 on alt=2, 72 on alt=3, etc.).
	if s.pktSize*3 > 3 {
		return s.pktSize*3 - 3
	}
	return 48
}

func (u *USBTransport) SupportsWBS() bool {
	if u == nil {
		return false
	}
	for _, alt := range []uint8{4, 5, 3} {
		if mps, ok := u.scoAltSizes[alt]; ok && mps >= 25 && mps <= 49 {
			return true
		}
	}
	return false
}

func (u *USBTransport) pickSCOAlt(txPktLen int, forcedAlt uint8) (uint8, int) {
	return u.pickSCOAltForCodec(txPktLen, 1, forcedAlt)
}

func (u *USBTransport) pickSCOAltForCodec(txPktLen int, codec uint8, forcedAlt uint8) (uint8, int) {
	if forcedAlt > 0 {
		if mps, ok := u.scoAltSizes[forcedAlt]; ok && mps > 0 && int(mps) <= 49 {
			return forcedAlt, int(mps)
		}
	}
	if codec == 2 && len(u.scoAltSizes) > 0 {
		// Wideband mSBC uses 60-byte H2 frames (63B w/ HCI header): prefer alt 4 (33 B/ms) or alt 5 (49 B/ms), fallback alt 3 (25 B/ms).
		need := 3 + txPktLen
		if need < 63 {
			need = 63
		}
		for _, alt := range []uint8{4, 5, 3} {
			if mps, ok := u.scoAltSizes[alt]; ok && mps > 0 && int(mps) <= 49 && int(mps)*3 >= need {
				return alt, int(mps)
			}
		}
	}
	if len(u.scoAltSizes) > 0 && txPktLen > 48 {
		need := 3 + txPktLen
		for _, alt := range []uint8{2, 3, 4, 5} {
			if mps, ok := u.scoAltSizes[alt]; ok && mps > 0 && int(mps) <= 49 && int(mps)*3 >= need {
				return alt, int(mps)
			}
		}
	}
	return 2, scoISOPktSize
}

func (u *USBTransport) StartSCO(onData func([]byte)) (*SCOSession, error) {
	return u.StartSCOForConfig(48, 0, onData)
}

func (u *USBTransport) StartSCOForConfig(txPktLen int, forcedAlt uint8, onData func([]byte)) (*SCOSession, error) {
	return u.StartSCOForCodec(txPktLen, 1, forcedAlt, onData)
}

func (u *USBTransport) StartSCOForCodec(txPktLen int, codec uint8, forcedAlt uint8, onData func([]byte)) (*SCOSession, error) {
	alt, pktSize := u.pickSCOAltForCodec(txPktLen, codec, forcedAlt)
	fd := u.file.Fd()
	iface := uint32(1)
	if _, err := ioctl(fd, usbdevfsClaimInterface, unsafe.Pointer(&iface)); err != nil {
		return nil, fmt.Errorf("claim interface 1 (SCO): %w", err)
	}
	setAlt := usbfsSetInterface{iface: 1, altsetting: uint32(alt)}
	if _, err := ioctl(fd, usbdevfsSetInterface, unsafe.Pointer(&setAlt)); err != nil {
		_, _ = ioctl(fd, usbdevfsReleaseInterface, unsafe.Pointer(&iface))
		return nil, fmt.Errorf("set interface 1 altsetting %d: %w", alt, err)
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
		alt:     alt,
		pktSize: pktSize,
		mmapMem: mem,
		freeOut: make(chan *scoURBSlot, numOut),
		stopCh:  make(chan struct{}),
		doneCh:  make(chan struct{}),
		onData:  onData,
	}

	bufCap := 256
	if scoISOPackets*pktSize < bufCap {
		bufCap = scoISOPackets * pktSize
	}
	makeSlot := func(idx int) *scoURBSlot {
		base := idx * stride
		urb := (*usbfsISOUrb)(unsafe.Pointer(&mem[base]))
		buf := mem[base+256 : base+256+bufCap]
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
	logDebugf("[USB-SCO] Interface 1 altsetting=%d active (0x83/0x03 ISO %dB/ms)", alt, pktSize)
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
		bufferLength:    int32(inPackets * s.pktSize),
		numberOfPackets: inPackets,
		userContext:     unsafe.Pointer(sl),
	}
	for i := 0; i < inPackets; i++ {
		u.isoFrameDesc[i].length = uint32(s.pktSize)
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
			if !s.isClosed() {
				logWarnf("[USB-SCO] ReapURB error: %v", err)
			}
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
				off := i * s.pktSize
				end := off + int(d.actualLength)
				if end <= len(sl.buf) {
					if !s.loggedRX {
						s.loggedRX = true
						logTracef("[USB-SCO] First RX ISO frame len=%d hex=%x", d.actualLength, sl.buf[off:end])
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
			s.txURBs++
			if urb.status != 0 {
				s.txISOErrs++
				if !s.loggedTXErr && !s.isClosed() {
					s.loggedTXErr = true
					logWarnf("[USB-SCO] TX URB error status=%d", urb.status)
				}
			} else {
				for i := 0; i < int(urb.numberOfPackets); i++ {
					d := urb.isoFrameDesc[i]
					if d.status != 0 {
						s.txISOErrs++
						if !s.loggedTXErr && !s.isClosed() {
							s.loggedTXErr = true
							logWarnf("[USB-SCO] TX ISO frame[%d] error status=%d len=%d actual=%d",
								i, d.status, d.length, d.actualLength)
						}
						break
					}
				}
			}
			select {
			case s.freeOut <- sl:
			default:
			}
		}
	}
}

func (s *SCOSession) WriteSCO(pkt []byte) {
	if len(pkt) == 0 || len(pkt) > scoISOPackets*s.pktSize || len(pkt) > 256 {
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
	nPkts := (len(pkt) + s.pktSize - 1) / s.pktSize
	if nPkts > scoISOPackets {
		select {
		case s.freeOut <- sl:
		default:
		}
		return
	}
	if !s.loggedTX {
		s.loggedTX = true
		preview := len(pkt)
		if preview > 18 {
			preview = 18
		}
		logTracef("[USB-SCO] First TX ISO pkt len=%d nPkts=%d alt=%d mps=%d hex=%x",
			len(pkt), nPkts, s.alt, s.pktSize, pkt[:preview])
	}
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
		l := s.pktSize
		if rem < l {
			l = rem
		}
		u.isoFrameDesc[i].length = uint32(l)
		rem -= l
	}
	if _, err := ioctl(s.fd, usbdevfsSubmitURB, unsafe.Pointer(u)); err != nil {
		s.txISOErrs++
		if !s.loggedTXErr && !s.isClosed() {
			s.loggedTXErr = true
			logWarnf("[USB-SCO] TX URB submit error: %v", err)
		}
		select {
		case s.freeOut <- sl:
		default:
		}
	}
}

func (s *SCOSession) isClosed() bool {
	s.closeMu.Lock()
	closed := s.closed
	s.closeMu.Unlock()
	return closed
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
	logDebugf("[USB-SCO] Interface 1 released")
}
