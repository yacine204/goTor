package utils

import (
	"bytes"
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"sync"
	"time"
	"torrent/core"
)

var peerID = "-TR0001-" + fmt.Sprintf("%012d", rand.N(1000000000000))

var failedPeers = make(map[string]bool)
var failedPeersMutex sync.Mutex

type PeerConn struct {
	Conn    net.Conn
	Peer    PeerNode
	PeerID  string
	writeMu sync.Mutex
}

func (pc *PeerConn) Write(b []byte) (int, error) {
	pc.writeMu.Lock()
	defer pc.writeMu.Unlock()
	return pc.Conn.Write(b)
}

type PeerState int

const (
	Choke         PeerState = 0
	Unchoke       PeerState = 1
	Interested    PeerState = 2
	NotInterested PeerState = 3
	Have          PeerState = 4
	Bitfield      PeerState = 5
	Request       PeerState = 6
	Piece         PeerState = 7
)

func ConnectToPeer(peers []PeerNode) (PeerConn, error) {
	var wg sync.WaitGroup
	var mutex sync.Mutex

	var peerConn PeerConn
	var wonRace bool

	for _, peer := range peers {
		wg.Add(1)

		go func(p PeerNode) {
			defer wg.Done()

			conn, err := net.DialTimeout("tcp", net.JoinHostPort(p.Ip, p.Port), 5*time.Second)
			if err != nil {
				failedPeersMutex.Lock()
				failedPeers[p.Ip+":"+p.Port] = true
				failedPeersMutex.Unlock()
				fmt.Printf("error: %s\n", err)
				return
			}

			mutex.Lock()
			defer mutex.Unlock()

			if wonRace {
				conn.Close()
				return
			}

			wonRace = true
			peerConn = PeerConn{
				Peer: p,
				Conn: conn,
			}
		}(peer)
	}

	wg.Wait()

	if !wonRace {
		return PeerConn{}, fmt.Errorf("no peers could be connected")
	}
	return peerConn, nil
}

func ConnectAndHandshake(torrent *core.TorrentMetaData, mg *Manager) (*PeerConn, error) {
	for {
		peers := ConnectTrackersAsync(torrent)
		liveKeys := mg.LiveKeys()

		var filteredPeers []PeerNode
		failedPeersMutex.Lock()

		for _, p := range peers {
			key := p.Ip + ":" + p.Port
			if !failedPeers[key] && !liveKeys[key] {
				filteredPeers = append(filteredPeers, p)
			}
		}

		if len(filteredPeers) == 0 && mg.NumLive() == 0 {
			fmt.Printf("all peers failed, resetting failed list\n")
			for k := range failedPeers {
				delete(failedPeers, k)
			}
			filteredPeers = peers
		}

		failedPeersMutex.Unlock()

		peerConn, err := ConnectToPeer(filteredPeers)
		if err != nil {
			return nil, fmt.Errorf("failed to connect to peer: %w", err)
		}

		_, ok, err := BitTorrentHandShake(&peerConn, torrent)
		if err != nil {
			peerConn.Conn.Close()
			failedPeersMutex.Lock()
			failedPeers[peerConn.Peer.Ip+":"+peerConn.Peer.Port] = true
			failedPeersMutex.Unlock()
			fmt.Printf("handshake error: %s, retrying\n", err)
			time.Sleep(1 * time.Second)
			continue
		}
		if !ok {
			peerConn.Conn.Close()
			failedPeersMutex.Lock()
			failedPeers[peerConn.Peer.Ip+":"+peerConn.Peer.Port] = true
			failedPeersMutex.Unlock()
			fmt.Printf("handshake rejected, retrying\n")
			time.Sleep(1 * time.Second)
			continue
		}

		return &peerConn, nil
	}
}

func BitTorrentHandShake(peer *PeerConn, torrent *core.TorrentMetaData) (*net.Conn, bool, error) {
	h := sha1.New()
	h.Write(torrent.RawInfoBytes)
	info_hash := h.Sum(nil)

	handshake := make([]byte, 68)
	handshake[0] = 19
	copy(handshake[1:20], []byte("BitTorrent protocol"))
	copy(handshake[28:48], info_hash)
	copy(handshake[48:68], []byte(peerID))

	n, err := peer.Write(handshake)
	if err != nil {
		return nil, false, fmt.Errorf("%s", err)
	}

	if n != 68 {
		return nil, false, fmt.Errorf("incomplete handshake write: wrote %d bytes", n)
	}

	response := make([]byte, 68)

	rn, err := io.ReadFull(peer.Conn, response)
	if err != nil {
		return nil, false, fmt.Errorf("handshake read failed after %d bytes: %w", rn, err)
	}

	headerCheck := int(response[0]) == 19
	protocolCheck := string(response[1:20]) == "BitTorrent protocol"
	infoHashCheck := bytes.Equal(response[28:48], info_hash)

	if headerCheck && protocolCheck && infoHashCheck {
		peer.PeerID = string(response[48:68])
		return &peer.Conn, true, nil
	}

	return nil, false, fmt.Errorf("handshake failed: header=%v, protocol=%v, info_hash=%v",
		headerCheck, protocolCheck, infoHashCheck)
}

func BitLoop(peerConn *PeerConn, torrent *core.TorrentMetaData, downloadPath string, mg *Manager) {
	pendingRequests := make(map[int]map[int]time.Time)
	myPiece := -1

	defer func() {
		mg.RemovePeer(peerConn)
		failedPeersMutex.Lock()
		failedPeers[peerConn.Peer.Ip+":"+peerConn.Peer.Port] = true
		failedPeersMutex.Unlock()
		if myPiece >= 0 {
			mg.ReleasePiece(myPiece)
		}
		peerConn.Conn.Close()
	}()

	const stallTimeout = 30 * time.Second

	for {
		peerConn.Conn.SetReadDeadline(time.Now().Add(stallTimeout))

		messageLen := make([]byte, 4)
		_, err := io.ReadFull(peerConn.Conn, messageLen)
		if err != nil {
			fmt.Printf("Connection error: %s\n", err)
			return
		}

		length := binary.BigEndian.Uint32(messageLen)
		fmt.Printf("received message length: %d\n", length)

		if length == 0 {
			continue
		}

		message := make([]byte, length)
		_, err = io.ReadFull(peerConn.Conn, message)
		if err != nil {
			fmt.Printf("Failed to read message: %s\n", err)
			return
		}

		messageId := message[0]
		payload := message[1:]
		fmt.Printf("message ID: %d (payload size: %d bytes)\n", messageId, len(payload))

		switch messageId {
		case byte(Choke):
			fmt.Printf("Choked!")
			return

		case byte(Request):
			pieceIdx := binary.BigEndian.Uint32(payload[0:4])
			if mg.IsDone(int(pieceIdx)) {
				sendPiece(peerConn, torrent, int(pieceIdx), downloadPath)
			}

		case byte(Bitfield):
			hasPiecesINeed := false
			numPieces := len(torrent.Info.Pieces)

			for i := 0; i < len(payload)*8 && i < numPieces; i++ {
				byteIndex := i / 8
				bitIndex := uint(i % 8)
				hasPiece := (payload[byteIndex] >> (7 - bitIndex)) & 1

				if hasPiece == 1 && !mg.IsDone(i) {
					hasPiecesINeed = true
					break
				}
			}

			if hasPiecesINeed {
				sendInterested(peerConn)
				fmt.Println("sent Interested!")
			} else {
				sendNotInterested(peerConn)
				fmt.Println("sent Not Interested")
			}

		case byte(Unchoke):
			if myPiece == -1 {
				if idx, ok := mg.NextPiece(); ok {
					myPiece = idx
					sendRequest(torrent, peerConn, myPiece, downloadPath, mg, pendingRequests)
				} else if mg.AllDone() {
					return
				}
			}

		case byte(Have):
			pieceIndex := int(binary.BigEndian.Uint32(payload[0:4]))
			if myPiece == -1 && !mg.IsDone(pieceIndex) {
				if idx, ok := mg.NextPiece(); ok {
					myPiece = idx
					sendRequest(torrent, peerConn, myPiece, downloadPath, mg, pendingRequests)
				}
			}

		case byte(Piece):
			pieceIndex := int(binary.BigEndian.Uint32(payload[0:4]))
			begin := int(binary.BigEndian.Uint32(payload[4:8]))
			data := payload[8:]

			numPieces := len(torrent.Info.Pieces)
			if pieceIndex < 0 || pieceIndex >= numPieces {
				fmt.Printf("invalid piece index %d\n", pieceIndex)
				break
			}
			pieceLen := int(torrent.Info.Piece_length)
			if pieceIndex == numPieces-1 {
				totalLen := core.TorrentTotalLength(*torrent)
				pieceLen = int(totalLen - int64(numPieces-1)*int64(torrent.Info.Piece_length))
			}
			blockSize := 16384
			if begin < 0 || begin%blockSize != 0 || begin >= pieceLen {
				fmt.Printf("invalid block offset %d for piece %d\n", begin, pieceIndex)
				break
			}
			want := blockSize
			if begin+want > pieceLen {
				want = pieceLen - begin
			}
			if len(data) != want {
				fmt.Printf("block size mismatch: got %d want %d (piece %d offset %d)\n",
					len(data), want, pieceIndex, begin)
				break
			}

			fmt.Printf("received piece %d block at offset %d (%d bytes)\n", pieceIndex, begin, len(data))

			if mg.IsDone(pieceIndex) {
				break
			}

			if pendingRequests[pieceIndex] != nil {
				delete(pendingRequests[pieceIndex], begin)
			}

			success := WritePieceToFile(torrent, pieceIndex, begin, data, downloadPath)

			if !success {
				fmt.Printf("error saving block for piece %d at offset %d\n", pieceIndex, begin)
				mg.ReleasePiece(pieceIndex)
				mg.ClearBlocks(pieceIndex)
				myPiece = -1
				delete(pendingRequests, pieceIndex)
				break
			}
			mg.MarkBlockReceived(pieceIndex, begin)
			fmt.Printf("saved block for piece %d at offset %d\n", pieceIndex, begin)

			
			actualLen := pieceLen
			totalBlocks := (actualLen + blockSize - 1) / blockSize

			if mg.CountReceived(pieceIndex) < totalBlocks {
				sendRequest(torrent, peerConn, pieceIndex, downloadPath, mg, pendingRequests)
				break
			}

			fmt.Printf("piece %d is complete\n", pieceIndex)

			fullPiece := ReadPieceFromFiles(torrent, pieceIndex, downloadPath)
			if len(fullPiece) == 0 {
				mg.ReleasePiece(pieceIndex)
				mg.ClearBlocks(pieceIndex)
				myPiece = -1
				delete(pendingRequests, pieceIndex)
				break
			}

			h := sha1.New()
			h.Write(fullPiece)
			hash := h.Sum(nil)

			expectedHash := torrent.Info.Pieces[pieceIndex]

			if !bytes.Equal(hash, expectedHash[:]) {
				fmt.Printf("piece %d verification failed, re-requesting...\n", pieceIndex)
				mg.ReleasePiece(pieceIndex)
				mg.ClearBlocks(pieceIndex)
				myPiece = -1
				delete(pendingRequests, pieceIndex)
				break
			}

			fmt.Printf("piece %d verified!\n", pieceIndex)

			mg.MarkDone(pieceIndex)
			mg.BroadcastHave(pieceIndex)
			mg.ClearBlocks(pieceIndex)
			delete(pendingRequests, pieceIndex)
			myPiece = -1

			if idx, ok := mg.NextPiece(); ok {
				myPiece = idx
				sendRequest(torrent, peerConn, myPiece, downloadPath, mg, pendingRequests)
			} else if mg.AllDone() {
				return
			}

		default:
			fmt.Printf("Unknown message ID: %d\n", messageId)
		}
	}
}

func sendRequest(torrent *core.TorrentMetaData, peerConn *PeerConn, pieceIdx int, downloadPath string,
	mg *Manager, pendingRequests map[int]map[int]time.Time) {

	blockSize := 16384
	pieceLength := int(torrent.Info.Piece_length)

	numPieces := len(torrent.Info.Pieces)
	if pieceIdx == numPieces-1 {
		totalLen := core.TorrentTotalLength(*torrent)
		pieceLength = int(totalLen - int64(numPieces-1)*torrent.Info.Piece_length)
	}

	const targetInFlight = 32
	const pendingTimeout = 10 * time.Second
	now := time.Now()

	inflight := 0
	if pendingRequests[pieceIdx] != nil {
		for begin, t := range pendingRequests[pieceIdx] {
			if mg.BlockReceived(pieceIdx, begin) || now.Sub(t) >= pendingTimeout {
				delete(pendingRequests[pieceIdx], begin)
				continue
			}
			inflight++
		}
	}

	if inflight >= targetInFlight {
		return
	}

	for begin := 0; begin < pieceLength && inflight < targetInFlight; begin += blockSize {
		if mg.BlockReceived(pieceIdx, begin) {
			continue
		}
		if pendingRequests[pieceIdx] != nil {
			if t, ok := pendingRequests[pieceIdx][begin]; ok && now.Sub(t) < pendingTimeout {
				continue
			}
		}

		actualSize := blockSize
		if begin+blockSize > pieceLength {
			actualSize = pieceLength - begin
		}

		msg := make([]byte, 17)
		binary.BigEndian.PutUint32(msg[0:4], 13)
		msg[4] = byte(Request)
		binary.BigEndian.PutUint32(msg[5:9], uint32(pieceIdx))
		binary.BigEndian.PutUint32(msg[9:13], uint32(begin))
		binary.BigEndian.PutUint32(msg[13:17], uint32(actualSize))
		peerConn.Write(msg)
		fmt.Printf("requested piece %d block at offset %d\n", pieceIdx, begin)

		if pendingRequests[pieceIdx] == nil {
			pendingRequests[pieceIdx] = make(map[int]time.Time)
		}
		pendingRequests[pieceIdx][begin] = now
		inflight++
	}
}


func sendInterested(peerConn *PeerConn) {
	msg := make([]byte, 5)
	binary.BigEndian.PutUint32(msg[0:4], 1)
	msg[4] = byte(Interested)
	peerConn.Write(msg)
}

func sendNotInterested(peerConn *PeerConn) {
	msg := make([]byte, 5)
	binary.BigEndian.PutUint32(msg[0:4], 1)
	msg[4] = byte(NotInterested)
	peerConn.Write(msg)
}

func sendPiece(peerConn *PeerConn, torrent *core.TorrentMetaData, pieceIndex int, downloadPath string) {
	fullPiece := ReadPieceFromFiles(torrent, pieceIndex, downloadPath)
	if len(fullPiece) == 0 {
		fmt.Printf("Piece %d not available to send\n", pieceIndex)
		return
	}

	blockSize := 16384

	for begin := 0; begin < len(fullPiece); begin += blockSize {
		end := begin + blockSize
		if end > len(fullPiece) {
			end = len(fullPiece)
		}
		block := fullPiece[begin:end]

		msg := make([]byte, 13+len(block))
		binary.BigEndian.PutUint32(msg[0:4], uint32(9+len(block)))
		msg[4] = byte(Piece)
		binary.BigEndian.PutUint32(msg[5:9], uint32(pieceIndex))
		binary.BigEndian.PutUint32(msg[9:13], uint32(begin))
		copy(msg[13:], block)
		peerConn.Write(msg)
	}
	fmt.Printf("Sent piece %d (%d bytes) to peer\n", pieceIndex, len(fullPiece))
}

func sendHave(peerConn *PeerConn, pieceIndex int) {
	msg := make([]byte, 9)
	binary.BigEndian.PutUint32(msg[0:4], 5)
	msg[4] = byte(Have)
	binary.BigEndian.PutUint32(msg[5:9], uint32(pieceIndex))
	peerConn.Write(msg)
	fmt.Printf("sent Have for piece %d\n", pieceIndex)
}