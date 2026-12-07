package main

import (
	"encoding/binary"
	"fmt"
	"log"
	"sync"
	"time"
)

const (
	l2capCIDSignalling = 0x0001

	l2capPSMSDP    = 0x0001
	l2capPSMRFCOMM = 0x0003

	l2capCmdReject     = 0x01
	l2capConnReq       = 0x02
	l2capConnResp      = 0x03
	l2capConfigReq     = 0x04
	l2capConfigResp    = 0x05
	l2capDisconnReq    = 0x06
	l2capDisconnResp   = 0x07
	l2capEchoReq       = 0x08
	l2capEchoResp      = 0x09
	l2capInfoReq       = 0x0a
	l2capInfoResp      = 0x0b
)

type L2CAPChannel struct {
	Handle    uint16
	LocalCID  uint16
	RemoteCID uint16
	PSM       uint16
	PeerMTU   uint16
	LocalMTU  uint16
	Open      bool
	openCh    chan error
	inConfig  bool
	outConfig bool
}

type PSMHandler interface {
	OnChannelOpen(ch *L2CAPChannel)
	OnChannelData(ch *L2CAPChannel, data []byte)
	OnChannelClose(ch *L2CAPChannel)
}

type L2CAPManager struct {
	hci      *HCIManager
	verbose  bool
	mu       sync.RWMutex
	nextCID  uint16
	nextSig  uint8
	channels map[uint16]*L2CAPChannel // localCID -> channel
	psmMap   map[uint16]PSMHandler
}

func NewL2CAPManager(hci *HCIManager, verbose bool) *L2CAPManager {
	return &L2CAPManager{
		hci:      hci,
		verbose:  verbose,
		nextCID:  0x0040,
		nextSig:  1,
		channels: make(map[uint16]*L2CAPChannel),
		psmMap:   make(map[uint16]PSMHandler),
	}
}

func (l *L2CAPManager) RegisterPSM(psm uint16, h PSMHandler) {
	l.mu.Lock()
	l.psmMap[psm] = h
	l.mu.Unlock()
}

func (l *L2CAPManager) HandleDisconnect(handle uint16) {
	l.mu.Lock()
	var closed []*L2CAPChannel
	for cid, ch := range l.channels {
		if ch.Handle == handle {
			closed = append(closed, ch)
			delete(l.channels, cid)
		}
	}
	l.mu.Unlock()
	for _, ch := range closed {
		if h, ok := l.psmMap[ch.PSM]; ok && h != nil {
			h.OnChannelClose(ch)
		}
	}
}

func (l *L2CAPManager) Send(ch *L2CAPChannel, data []byte) error {
	return l.hci.SendL2CAP(ch.Handle, ch.RemoteCID, data)
}

func (l *L2CAPManager) Connect(handle uint16, psm uint16) (*L2CAPChannel, error) {
	l.mu.Lock()
	localCID := l.nextCID
	l.nextCID++
	if l.nextCID < 0x0040 {
		l.nextCID = 0x0040
	}
	localMTU := uint16(1024)
	if psm == l2capPSMSDP {
		localMTU = 672
	}
	openCh := make(chan error, 1)
	ch := &L2CAPChannel{
		Handle:   handle,
		LocalCID: localCID,
		PSM:      psm,
		PeerMTU:  672,
		LocalMTU: localMTU,
		openCh:   openCh,
	}
	l.channels[localCID] = ch
	l.mu.Unlock()

	req := make([]byte, 4)
	binary.LittleEndian.PutUint16(req[0:2], psm)
	binary.LittleEndian.PutUint16(req[2:4], localCID)
	l.sendSig(handle, l2capConnReq, l.nextSigID(), req)

	select {
	case err := <-openCh:
		if err != nil {
			l.mu.Lock()
			delete(l.channels, localCID)
			l.mu.Unlock()
			return nil, err
		}
		return ch, nil
	case <-time.After(5 * time.Second):
		l.mu.Lock()
		delete(l.channels, localCID)
		l.mu.Unlock()
		return nil, fmt.Errorf("L2CAP connect timeout PSM=0x%04x", psm)
	}
}

func (l *L2CAPManager) Disconnect(ch *L2CAPChannel) {
	if ch == nil {
		return
	}
	req := make([]byte, 4)
	binary.LittleEndian.PutUint16(req[0:2], ch.RemoteCID)
	binary.LittleEndian.PutUint16(req[2:4], ch.LocalCID)
	l.sendSig(ch.Handle, l2capDisconnReq, l.nextSigID(), req)

	l.mu.Lock()
	delete(l.channels, ch.LocalCID)
	l.mu.Unlock()
}

func (l *L2CAPManager) HandlePDU(handle uint16, cid uint16, payload []byte) {
	if cid == l2capCIDSignalling {
		l.handleSignalling(handle, payload)
		return
	}

	l.mu.RLock()
	ch, ok := l.channels[cid]
	var h PSMHandler
	if ok {
		h = l.psmMap[ch.PSM]
	}
	l.mu.RUnlock()

	if !ok || h == nil {
		if l.verbose {
			log.Printf("[L2CAP] Data for unknown local CID=0x%04x len=%d", cid, len(payload))
		}
		return
	}
	h.OnChannelData(ch, payload)
}

func (l *L2CAPManager) sendSig(handle uint16, code uint8, id uint8, data []byte) {
	pkt := make([]byte, 4+len(data))
	pkt[0] = code
	pkt[1] = id
	binary.LittleEndian.PutUint16(pkt[2:4], uint16(len(data)))
	copy(pkt[4:], data)
	_ = l.hci.SendL2CAP(handle, l2capCIDSignalling, pkt)
}

func (l *L2CAPManager) nextSigID() uint8 {
	l.mu.Lock()
	id := l.nextSig
	l.nextSig++
	if l.nextSig == 0 {
		l.nextSig = 1
	}
	l.mu.Unlock()
	return id
}

func (l *L2CAPManager) handleSignalling(handle uint16, payload []byte) {
	off := 0
	for off+4 <= len(payload) {
		code := payload[off]
		id := payload[off+1]
		sigLen := int(binary.LittleEndian.Uint16(payload[off+2 : off+4]))
		off += 4
		if off+sigLen > len(payload) {
			break
		}
		data := payload[off : off+sigLen]
		off += sigLen

		switch code {
		case l2capInfoReq:
			if len(data) < 2 {
				continue
			}
			infoType := binary.LittleEndian.Uint16(data[0:2])
			switch infoType {
			case 0x0002: // Extended features
				resp := make([]byte, 8)
				binary.LittleEndian.PutUint16(resp[0:2], infoType)
				binary.LittleEndian.PutUint16(resp[2:4], 0x0000) // Success
				binary.LittleEndian.PutUint32(resp[4:8], 0x00000000)
				l.sendSig(handle, l2capInfoResp, id, resp)
			case 0x0003: // Fixed channels
				resp := make([]byte, 12)
				binary.LittleEndian.PutUint16(resp[0:2], infoType)
				binary.LittleEndian.PutUint16(resp[2:4], 0x0000) // Success
				resp[4] = 0x02                                   // Signalling channel 0x0001
				l.sendSig(handle, l2capInfoResp, id, resp)
			default:
				resp := make([]byte, 4)
				binary.LittleEndian.PutUint16(resp[0:2], infoType)
				binary.LittleEndian.PutUint16(resp[2:4], 0x0001) // Not supported
				l.sendSig(handle, l2capInfoResp, id, resp)
			}

		case l2capConnReq:
			if len(data) < 4 {
				continue
			}
			psm := binary.LittleEndian.Uint16(data[0:2])
			srcCID := binary.LittleEndian.Uint16(data[2:4])

			l.mu.Lock()
			h, supported := l.psmMap[psm]
			var localCID uint16
			var ch *L2CAPChannel
			if supported && h != nil {
				localCID = l.nextCID
				l.nextCID++
				if l.nextCID < 0x0040 {
					l.nextCID = 0x0040
				}
				localMTU := uint16(1024)
				if psm == l2capPSMSDP {
					localMTU = 672
				}
				ch = &L2CAPChannel{
					Handle:    handle,
					LocalCID:  localCID,
					RemoteCID: srcCID,
					PSM:       psm,
					PeerMTU:   672,
					LocalMTU:  localMTU,
				}
				l.channels[localCID] = ch
			}
			l.mu.Unlock()

			resp := make([]byte, 8)
			binary.LittleEndian.PutUint16(resp[0:2], localCID)
			binary.LittleEndian.PutUint16(resp[2:4], srcCID)
			if !supported || h == nil {
				log.Printf("[L2CAP] Rejecting ConnReq for unsupported PSM=0x%04x", psm)
				binary.LittleEndian.PutUint16(resp[4:6], 0x0002) // PSM not supported
				binary.LittleEndian.PutUint16(resp[6:8], 0x0000)
				l.sendSig(handle, l2capConnResp, id, resp)
				continue
			}

			if l.verbose {
				log.Printf("[L2CAP] ConnReq PSM=0x%04x srcCID=0x%04x -> localCID=0x%04x", psm, srcCID, localCID)
			}
			binary.LittleEndian.PutUint16(resp[4:6], 0x0000) // Connection successful
			binary.LittleEndian.PutUint16(resp[6:8], 0x0000)
			l.sendSig(handle, l2capConnResp, id, resp)

			// Initiate our Configuration Request (MTU option)
			cfgReq := make([]byte, 8)
			binary.LittleEndian.PutUint16(cfgReq[0:2], srcCID)
			binary.LittleEndian.PutUint16(cfgReq[2:4], 0x0000) // Flags
			cfgReq[4] = 0x01                                   // Option: MTU
			cfgReq[5] = 0x02                                   // Length: 2
			binary.LittleEndian.PutUint16(cfgReq[6:8], ch.LocalMTU)
			l.sendSig(handle, l2capConfigReq, l.nextSigID(), cfgReq)

		case l2capConnResp:
			if len(data) < 8 {
				continue
			}
			dstCID := binary.LittleEndian.Uint16(data[0:2])
			srcCID := binary.LittleEndian.Uint16(data[2:4])
			result := binary.LittleEndian.Uint16(data[4:6])
			l.mu.Lock()
			ch, ok := l.channels[srcCID]
			if ok {
				if result == 0x0001 {
					// Pending - keep waiting
					l.mu.Unlock()
					continue
				}
				if result != 0x0000 {
					openCh := ch.openCh
					ch.openCh = nil
					l.mu.Unlock()
					if openCh != nil {
						openCh <- fmt.Errorf("L2CAP ConnResp error result=0x%04x", result)
					}
					continue
				}
				ch.RemoteCID = dstCID
			}
			l.mu.Unlock()
			if ok {
				cfgReq := make([]byte, 8)
				binary.LittleEndian.PutUint16(cfgReq[0:2], dstCID)
				binary.LittleEndian.PutUint16(cfgReq[2:4], 0x0000)
				cfgReq[4] = 0x01
				cfgReq[5] = 0x02
				binary.LittleEndian.PutUint16(cfgReq[6:8], ch.LocalMTU)
				l.sendSig(handle, l2capConfigReq, l.nextSigID(), cfgReq)
			}

		case l2capConfigReq:
			if len(data) < 4 {
				continue
			}
			dstCID := binary.LittleEndian.Uint16(data[0:2])
			flags := binary.LittleEndian.Uint16(data[2:4])
			opts := data[4:]

			l.mu.Lock()
			ch, ok := l.channels[dstCID]
			var openCh chan error
			if ok {
				// Parse MTU option if present
				i := 0
				for i+2 <= len(opts) {
					optType := opts[i] & 0x7f
					optLen := int(opts[i+1])
					i += 2
					if i+optLen > len(opts) {
						break
					}
					if optType == 0x01 && optLen == 2 {
						ch.PeerMTU = binary.LittleEndian.Uint16(opts[i : i+2])
					}
					i += optLen
				}
				ch.inConfig = true
				if ch.outConfig && !ch.Open {
					ch.Open = true
					openCh = ch.openCh
					ch.openCh = nil
				}
			}
			l.mu.Unlock()

			if !ok {
				continue
			}
			resp := make([]byte, 6)
			binary.LittleEndian.PutUint16(resp[0:2], ch.RemoteCID)
			binary.LittleEndian.PutUint16(resp[2:4], flags&0x0001)
			binary.LittleEndian.PutUint16(resp[4:6], 0x0000) // Success
			l.sendSig(handle, l2capConfigResp, id, resp)
			if openCh != nil {
				openCh <- nil
			}

		case l2capConfigResp:
			if len(data) < 6 {
				continue
			}
			srcCID := binary.LittleEndian.Uint16(data[0:2])
			l.mu.Lock()
			ch, ok := l.channels[srcCID]
			var h PSMHandler
			var openCh chan error
			if ok {
				ch.outConfig = true
				if (ch.openCh == nil || ch.inConfig) && !ch.Open {
					ch.Open = true
					h = l.psmMap[ch.PSM]
					openCh = ch.openCh
					ch.openCh = nil
				}
			}
			l.mu.Unlock()
			if openCh != nil {
				openCh <- nil
			} else if ok && h != nil && ch.Open {
				if l.verbose {
					log.Printf("[L2CAP] Channel OPEN PSM=0x%04x localCID=0x%04x remoteCID=0x%04x peerMTU=%d",
						ch.PSM, ch.LocalCID, ch.RemoteCID, ch.PeerMTU)
				}
				h.OnChannelOpen(ch)
			}

		case l2capDisconnReq:
			if len(data) < 4 {
				continue
			}
			dstCID := binary.LittleEndian.Uint16(data[0:2])
			srcCID := binary.LittleEndian.Uint16(data[2:4])
			resp := make([]byte, 4)
			binary.LittleEndian.PutUint16(resp[0:2], dstCID)
			binary.LittleEndian.PutUint16(resp[2:4], srcCID)
			l.sendSig(handle, l2capDisconnResp, id, resp)

			l.mu.Lock()
			ch, ok := l.channels[dstCID]
			var h PSMHandler
			if ok {
				h = l.psmMap[ch.PSM]
				delete(l.channels, dstCID)
			}
			l.mu.Unlock()
			if ok && h != nil {
				h.OnChannelClose(ch)
			}

		case l2capEchoReq:
			l.sendSig(handle, l2capEchoResp, id, data)
		}
	}
}
