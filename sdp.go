package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"log"
	"sync"
	"time"
)

// SDP PDU IDs
const (
	sdpErrorResponse                = 0x01
	sdpServiceSearchRequest         = 0x02
	sdpServiceSearchResponse        = 0x03
	sdpServiceAttributeRequest      = 0x04
	sdpServiceAttributeResponse     = 0x05
	sdpServiceSearchAttributeReq    = 0x06
	sdpServiceSearchAttributeResp   = 0x07
)

// Android Auto Wireless 128-bit Service UUID: 4de17a00-52cb-11e6-bdf4-0800200c9a66
var aaServiceUUID128 = []byte{
	0x4d, 0xe1, 0x7a, 0x00, 0x52, 0xcb, 0x11, 0xe6,
	0xbd, 0xf4, 0x08, 0x00, 0x20, 0x0c, 0x9a, 0x66,
}

type sdpAttr struct {
	id    uint16
	value []byte // encoded Data Element
}

type sdpRecord struct {
	handle uint32
	uuids  [][]byte // 16-byte canonical UUIDs for matching
	attrs  []sdpAttr
}

type SDPServer struct {
	l2cap   *L2CAPManager
	verbose bool
	records []sdpRecord

	clientMu sync.Mutex
	waiters  map[uint16]chan []byte
	nextTID  uint16
}

func NewSDPServer(l2cap *L2CAPManager, verbose bool) *SDPServer {
	s := &SDPServer{
		l2cap:   l2cap,
		verbose: verbose,
		waiters: make(map[uint16]chan []byte),
		nextTID: 1,
	}
	s.initRecords()
	return s
}

func uuid16To128(u uint16) []byte {
	// Bluetooth Base UUID: 00000000-0000-1000-8000-00805F9B34FB
	base := []byte{
		0x00, 0x00, byte(u >> 8), byte(u),
		0x00, 0x00, 0x10, 0x00,
		0x80, 0x00, 0x00, 0x80, 0x5f, 0x9b, 0x34, 0xfb,
	}
	return base
}

func uuid32To128(u uint32) []byte {
	base := []byte{
		byte(u >> 24), byte(u >> 16), byte(u >> 8), byte(u),
		0x00, 0x00, 0x10, 0x00,
		0x80, 0x00, 0x00, 0x80, 0x5f, 0x9b, 0x34, 0xfb,
	}
	return base
}

func deUint8(v uint8) []byte {
	return []byte{0x08, v}
}

func deUint16(v uint16) []byte {
	return []byte{0x09, byte(v >> 8), byte(v)}
}

func deUint32(v uint32) []byte {
	return []byte{0x0a, byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
}

func deUUID16(v uint16) []byte {
	return []byte{0x19, byte(v >> 8), byte(v)}
}

func deUUID128(u []byte) []byte {
	out := make([]byte, 1+16)
	out[0] = 0x1c
	copy(out[1:], u[:16])
	return out
}

func deString(s string) []byte {
	b := []byte(s)
	if len(b) <= 255 {
		out := make([]byte, 2+len(b))
		out[0] = 0x25
		out[1] = byte(len(b))
		copy(out[2:], b)
		return out
	}
	out := make([]byte, 3+len(b))
	out[0] = 0x26
	binary.BigEndian.PutUint16(out[1:3], uint16(len(b)))
	copy(out[3:], b)
	return out
}

func deSeq(items ...[]byte) []byte {
	total := 0
	for _, it := range items {
		total += len(it)
	}
	var out []byte
	if total <= 255 {
		out = make([]byte, 2, 2+total)
		out[0] = 0x35
		out[1] = byte(total)
	} else {
		out = make([]byte, 3, 3+total)
		out[0] = 0x36
		binary.BigEndian.PutUint16(out[1:3], uint16(total))
	}
	for _, it := range items {
		out = append(out, it...)
	}
	return out
}

func (s *SDPServer) initRecords() {
	// Record 1: Android Auto Wireless on RFCOMM Channel 1
	aaRec := sdpRecord{
		handle: 0x00010002,
		uuids: [][]byte{
			aaServiceUUID128,
			uuid16To128(0x1101), // SerialPort
			uuid16To128(0x0100), // L2CAP
			uuid16To128(0x0003), // RFCOMM
			uuid16To128(0x1002), // PublicBrowseRoot
		},
		attrs: []sdpAttr{
			{0x0000, deUint32(0x00010002)},
			{0x0001, deSeq(deUUID128(aaServiceUUID128), deUUID16(0x1101))},
			{0x0003, deUUID128(aaServiceUUID128)},
			{0x0004, deSeq(deSeq(deUUID16(0x0100)), deSeq(deUUID16(0x0003), deUint8(1)))},
			{0x0005, deSeq(deUUID16(0x1002))},
			{0x0100, deString("Android Auto Wireless")},
		},
	}

	// Record 2: HFP Hands-Free on RFCOMM Channel 2
	hfpRec := sdpRecord{
		handle: 0x00010003,
		uuids: [][]byte{
			uuid16To128(0x111e), // Handsfree
			uuid16To128(0x1203), // GenericAudio
			uuid16To128(0x0100), // L2CAP
			uuid16To128(0x0003), // RFCOMM
			uuid16To128(0x1002), // PublicBrowseRoot
		},
		attrs: []sdpAttr{
			{0x0000, deUint32(0x00010003)},
			{0x0001, deSeq(deUUID16(0x111e), deUUID16(0x1203))},
			{0x0004, deSeq(deSeq(deUUID16(0x0100)), deSeq(deUUID16(0x0003), deUint8(2)))},
			{0x0005, deSeq(deUUID16(0x1002))},
			{0x0009, deSeq(deSeq(deUUID16(0x111e), deUint16(0x0107)))},
			{0x0100, deString("BMW Handsfree")},
			{0x0311, deUint16(0x003f)},
		},
	}

	s.records = []sdpRecord{aaRec, hfpRec}
	log.Printf("[SDP] Registered Android Auto Wireless (Ch 1) and HFP Hands-Free (Ch 2)")
}

func (s *SDPServer) OnChannelOpen(ch *L2CAPChannel) {
	if s.verbose {
		log.Printf("[SDP] L2CAP channel open (handle=0x%04x)", ch.Handle)
	}
}

func (s *SDPServer) OnChannelClose(ch *L2CAPChannel) {
	if s.verbose {
		log.Printf("[SDP] L2CAP channel closed (handle=0x%04x)", ch.Handle)
	}
}

func parseDESeq(b []byte) (elem []byte, consumed int, ok bool) {
	if len(b) < 1 {
		return nil, 0, false
	}
	sizeIdx := b[0] & 0x07
	var hdrLen, dataLen int
	switch sizeIdx {
	case 0:
		hdrLen, dataLen = 1, 1
	case 1:
		hdrLen, dataLen = 1, 2
	case 2:
		hdrLen, dataLen = 1, 4
	case 3:
		hdrLen, dataLen = 1, 8
	case 4:
		hdrLen, dataLen = 1, 16
	case 5:
		if len(b) < 2 {
			return nil, 0, false
		}
		hdrLen, dataLen = 2, int(b[1])
	case 6:
		if len(b) < 3 {
			return nil, 0, false
		}
		hdrLen, dataLen = 3, int(binary.BigEndian.Uint16(b[1:3]))
	case 7:
		if len(b) < 5 {
			return nil, 0, false
		}
		hdrLen, dataLen = 5, int(binary.BigEndian.Uint32(b[1:5]))
	}
	if len(b) < hdrLen+dataLen {
		return nil, 0, false
	}
	return b[hdrLen : hdrLen+dataLen], hdrLen + dataLen, true
}

func extractUUIDs(seqBytes []byte) [][]byte {
	inner, _, ok := parseDESeq(seqBytes)
	if !ok {
		return nil
	}
	var out [][]byte
	off := 0
	for off < len(inner) {
		deType := inner[off] >> 3
		val, n, ok := parseDESeq(inner[off:])
		if !ok {
			break
		}
		off += n
		if deType == 3 { // UUID
			switch len(val) {
			case 2:
				out = append(out, uuid16To128(binary.BigEndian.Uint16(val)))
			case 4:
				out = append(out, uuid32To128(binary.BigEndian.Uint32(val)))
			case 16:
				u := make([]byte, 16)
				copy(u, val)
				out = append(out, u)
			}
		}
	}
	return out
}

func extractAttrRanges(seqBytes []byte) [][2]uint16 {
	inner, _, ok := parseDESeq(seqBytes)
	if !ok {
		return nil
	}
	var ranges [][2]uint16
	off := 0
	for off < len(inner) {
		val, n, ok := parseDESeq(inner[off:])
		if !ok {
			break
		}
		off += n
		if len(val) == 2 {
			id := binary.BigEndian.Uint16(val)
			ranges = append(ranges, [2]uint16{id, id})
		} else if len(val) == 4 {
			lo := binary.BigEndian.Uint16(val[0:2])
			hi := binary.BigEndian.Uint16(val[2:4])
			ranges = append(ranges, [2]uint16{lo, hi})
		}
	}
	return ranges
}

func (r *sdpRecord) matchesAll(uuids [][]byte) bool {
	if len(uuids) == 0 {
		return false
	}
	for _, want := range uuids {
		found := false
		for _, have := range r.uuids {
			if bytes.Equal(want, have) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (r *sdpRecord) encodeAttrs(ranges [][2]uint16) []byte {
	var items [][]byte
	for _, a := range r.attrs {
		matched := false
		for _, rg := range ranges {
			if a.id >= rg[0] && a.id <= rg[1] {
				matched = true
				break
			}
		}
		if matched {
			items = append(items, deUint16(a.id), a.value)
		}
	}
	if len(items) == 0 {
		return nil
	}
	return deSeq(items...)
}

func (s *SDPServer) sendError(ch *L2CAPChannel, tid uint16, errCode uint16) {
	resp := make([]byte, 7)
	resp[0] = sdpErrorResponse
	binary.BigEndian.PutUint16(resp[1:3], tid)
	binary.BigEndian.PutUint16(resp[3:5], 2)
	binary.BigEndian.PutUint16(resp[5:7], errCode)
	_ = s.l2cap.Send(ch, resp)
}

func (s *SDPServer) OnChannelData(ch *L2CAPChannel, data []byte) {
	if len(data) < 5 {
		return
	}
	pduID := data[0]
	tid := binary.BigEndian.Uint16(data[1:3])
	paramLen := int(binary.BigEndian.Uint16(data[3:5]))
	if len(data) < 5+paramLen {
		return
	}
	params := data[5 : 5+paramLen]

	switch pduID {
	case sdpServiceSearchRequest:
		_, seqN, ok := parseDESeq(params)
		if !ok || len(params) < seqN+3 {
			s.sendError(ch, tid, 0x0003)
			return
		}
		uuids := extractUUIDs(params[:seqN])
		maxRec := int(binary.BigEndian.Uint16(params[seqN : seqN+2]))
		var handles []uint32
		for _, r := range s.records {
			if r.matchesAll(uuids) {
				handles = append(handles, r.handle)
				if len(handles) >= maxRec {
					break
				}
			}
		}
		var body bytes.Buffer
		_ = binary.Write(&body, binary.BigEndian, uint16(len(handles)))
		_ = binary.Write(&body, binary.BigEndian, uint16(len(handles)))
		for _, h := range handles {
			_ = binary.Write(&body, binary.BigEndian, h)
		}
		body.WriteByte(0) // continuation state = 0

		resp := make([]byte, 5+body.Len())
		resp[0] = sdpServiceSearchResponse
		binary.BigEndian.PutUint16(resp[1:3], tid)
		binary.BigEndian.PutUint16(resp[3:5], uint16(body.Len()))
		copy(resp[5:], body.Bytes())
		_ = s.l2cap.Send(ch, resp)

	case sdpServiceAttributeRequest:
		if len(params) < 7 {
			s.sendError(ch, tid, 0x0003)
			return
		}
		handle := binary.BigEndian.Uint32(params[0:4])
		maxAttrBytes := int(binary.BigEndian.Uint16(params[4:6]))
		_, attrN, ok := parseDESeq(params[6:])
		if !ok || len(params) < 6+attrN+1 {
			s.sendError(ch, tid, 0x0003)
			return
		}
		ranges := extractAttrRanges(params[6 : 6+attrN])
		contOff := 0
		contLen := int(params[6+attrN])
		if contLen == 2 && len(params) >= 6+attrN+3 {
			contOff = int(binary.BigEndian.Uint16(params[6+attrN+1 : 6+attrN+3]))
		}
		var encoded []byte
		for _, r := range s.records {
			if r.handle == handle {
				encoded = r.encodeAttrs(ranges)
				break
			}
		}
		if encoded == nil {
			encoded = deSeq()
		}
		s.sendAttrChunked(ch, sdpServiceAttributeResponse, tid, encoded, contOff, maxAttrBytes)

	case sdpServiceSearchAttributeReq:
		_, seqN, ok := parseDESeq(params)
		if !ok || len(params) < seqN+3 {
			s.sendError(ch, tid, 0x0003)
			return
		}
		uuids := extractUUIDs(params[:seqN])
		maxAttrBytes := int(binary.BigEndian.Uint16(params[seqN : seqN+2]))
		_, attrN, ok2 := parseDESeq(params[seqN+2:])
		if !ok2 || len(params) < seqN+2+attrN+1 {
			s.sendError(ch, tid, 0x0003)
			return
		}
		ranges := extractAttrRanges(params[seqN+2 : seqN+2+attrN])
		contOff := 0
		contLen := int(params[seqN+2+attrN])
		if contLen == 2 && len(params) >= seqN+2+attrN+3 {
			contOff = int(binary.BigEndian.Uint16(params[seqN+2+attrN+1 : seqN+2+attrN+3]))
		}

		var matched [][]byte
		for _, r := range s.records {
			if r.matchesAll(uuids) {
				if enc := r.encodeAttrs(ranges); enc != nil {
					matched = append(matched, enc)
				}
			}
		}
		fullList := deSeq(matched...)
		if s.verbose {
			log.Printf("[SDP] ServiceSearchAttrReq uuids=%d matched=%d bytes=%d off=%d",
				len(uuids), len(matched), len(fullList), contOff)
		}
		s.sendAttrChunked(ch, sdpServiceSearchAttributeResp, tid, fullList, contOff, maxAttrBytes)

	case sdpServiceSearchAttributeResp:
		s.clientMu.Lock()
		w, ok := s.waiters[tid]
		if ok {
			delete(s.waiters, tid)
		}
		s.clientMu.Unlock()
		if ok {
			cp := make([]byte, len(params))
			copy(cp, params)
			w <- cp
		}
	}
}

func (s *SDPServer) sendAttrChunked(ch *L2CAPChannel, pduID uint8, tid uint16, full []byte, off int, maxAttrBytes int) {
	if maxAttrBytes <= 0 || maxAttrBytes > int(ch.PeerMTU)-16 {
		if int(ch.PeerMTU) > 32 {
			maxAttrBytes = int(ch.PeerMTU) - 16
		} else {
			maxAttrBytes = 256
		}
	}
	if off > len(full) {
		off = len(full)
	}
	end := off + maxAttrBytes
	var cont []byte
	if end < len(full) {
		cont = make([]byte, 3)
		cont[0] = 2
		binary.BigEndian.PutUint16(cont[1:3], uint16(end))
	} else {
		end = len(full)
		cont = []byte{0}
	}
	chunk := full[off:end]
	paramLen := 2 + len(chunk) + len(cont)
	resp := make([]byte, 5+paramLen)
	resp[0] = pduID
	binary.BigEndian.PutUint16(resp[1:3], tid)
	binary.BigEndian.PutUint16(resp[3:5], uint16(paramLen))
	binary.BigEndian.PutUint16(resp[5:7], uint16(len(chunk)))
	copy(resp[7:], chunk)
	copy(resp[7+len(chunk):], cont)
	_ = s.l2cap.Send(ch, resp)
}

func findRFCOMMChannelInDE(b []byte) (uint8, bool) {
	off := 0
	var sawRFCOMM bool
	for off < len(b) {
		deType := b[off] >> 3
		val, n, ok := parseDESeq(b[off:])
		if !ok {
			break
		}
		off += n
		if deType == 6 || deType == 7 { // Sequence / Alternative
			if ch, found := findRFCOMMChannelInDE(val); found {
				return ch, true
			}
		} else if deType == 3 && len(val) == 2 && binary.BigEndian.Uint16(val) == 0x0003 {
			sawRFCOMM = true
		} else if sawRFCOMM && deType == 1 && len(val) == 1 {
			return val[0], true
		}
	}
	return 0, false
}

func (s *SDPServer) QueryHFPAGChannel(handle uint16) (uint8, error) {
	ch, err := s.l2cap.Connect(handle, l2capPSMSDP)
	if err != nil {
		return 0, err
	}
	defer s.l2cap.Disconnect(ch)

	s.clientMu.Lock()
	tid := s.nextTID
	s.nextTID++
	waitCh := make(chan []byte, 1)
	s.waiters[tid] = waitCh
	s.clientMu.Unlock()

	searchPattern := deSeq(deUUID16(0x111f)) // HFP Audio Gateway
	attrRange := deSeq(deUint16(0x0004))     // ProtocolDescriptorList

	var body bytes.Buffer
	body.Write(searchPattern)
	_ = binary.Write(&body, binary.BigEndian, uint16(512))
	body.Write(attrRange)
	body.WriteByte(0) // ContinuationState = 0

	req := make([]byte, 5+body.Len())
	req[0] = sdpServiceSearchAttributeReq
	binary.BigEndian.PutUint16(req[1:3], tid)
	binary.BigEndian.PutUint16(req[3:5], uint16(body.Len()))
	copy(req[5:], body.Bytes())

	if err := s.l2cap.Send(ch, req); err != nil {
		s.clientMu.Lock()
		delete(s.waiters, tid)
		s.clientMu.Unlock()
		return 0, err
	}

	select {
	case params := <-waitCh:
		if len(params) < 2 {
			return 0, fmt.Errorf("short SDP response")
		}
		listLen := int(binary.BigEndian.Uint16(params[0:2]))
		if len(params) < 2+listLen {
			return 0, fmt.Errorf("truncated SDP response")
		}
		if rfCh, ok := findRFCOMMChannelInDE(params[2 : 2+listLen]); ok {
			return rfCh, nil
		}
		return 0, fmt.Errorf("HFP AG RFCOMM channel not found in SDP")
	case <-time.After(4 * time.Second):
		s.clientMu.Lock()
		delete(s.waiters, tid)
		s.clientMu.Unlock()
		return 0, fmt.Errorf("SDP query timeout")
	}
}
