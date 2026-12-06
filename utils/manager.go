package utils

import (
	"sync"
	"torrent/core"
    "sync/atomic"
)

type Manager struct {
    mu sync.Mutex
    done map[int]bool
    claimed map[int]bool
    total int
    peers []*PeerConn
    received map[int]map[int]bool 
    totalBytes int64
	doneBytes  atomic.Int64
	pieceLen   int64
	numPieces  int
}

func NewManager(torrent *core.TorrentMetaData) *Manager {
    n := len(torrent.Info.Pieces)
    return &Manager{
        done: make(map[int]bool, n),
        claimed: make(map[int]bool, n),
        total: n,
        received: make(map[int]map[int]bool),
        totalBytes: core.TorrentTotalLength(*torrent),
		pieceLen:   torrent.Info.Piece_length,
    }
}

func (m *Manager) pieceSize(idx int) int64 {
	if idx == m.total-1 {
		return m.totalBytes - int64(m.total-1)*m.pieceLen
	}
	return m.pieceLen
}

func (m *Manager)MarkDone(idx int){
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.done[idx] { 
		m.done[idx] = true
		m.doneBytes.Add(m.pieceSize(idx))
	}
	delete(m.claimed, idx)
}

func (m *Manager) NextPiece() (int, bool) {
    m.mu.Lock()
    defer m.mu.Unlock()
    for idx := 0; idx < m.total; idx++ {
        if !m.done[idx] && !m.claimed[idx] {
            m.claimed[idx] = true
            return idx, true
        }
    }
    return 0, false
}

func (m *Manager) ReleasePiece(idx int) {
    m.mu.Lock()
    defer m.mu.Unlock()
    delete(m.claimed, idx)
}

func (m *Manager) IsDone(idx int) bool {
    m.mu.Lock()
    defer m.mu.Unlock()
    return m.done[idx]
}

func (m *Manager) AllDone() bool {
    m.mu.Lock()
    defer m.mu.Unlock()
    return len(m.done) == m.total
}

func (m *Manager) AddPeer(pc *PeerConn) {
    m.mu.Lock()
    m.peers = append(m.peers, pc)
    m.mu.Unlock()
}

func (m *Manager) RemovePeer(pc *PeerConn) {
    m.mu.Lock()
    defer m.mu.Unlock()
    for i, p := range m.peers {
        if p == pc {
            m.peers = append(m.peers[:i], m.peers[i+1:]...)
            return
        }
    }
}

func (m *Manager) NumLive() int {
    m.mu.Lock()
    defer m.mu.Unlock()
    return len(m.peers)
}

func (m *Manager) BroadcastHave(idx int) {
    m.mu.Lock()
    peers := append([]*PeerConn(nil), m.peers...)
    m.mu.Unlock()
    for _, p := range peers {
        sendHave(p, idx)
    }
}

func (m *Manager) LiveKeys() map[string]bool {
    m.mu.Lock()
    defer m.mu.Unlock()
    keys := make(map[string]bool, len(m.peers))
    for _, p := range m.peers {
        keys[p.Peer.Ip+":"+p.Peer.Port] = true
    }
    return keys
}

func (m *Manager) MarkBlockReceived(pieceIdx, begin int) {
    m.mu.Lock()
    defer m.mu.Unlock()
    if m.received[pieceIdx] == nil {
        m.received[pieceIdx] = make(map[int]bool)
    }
    m.received[pieceIdx][begin] = true
}

func (m *Manager) BlockReceived(pieceIdx, begin int) bool {
    m.mu.Lock()
    defer m.mu.Unlock()
    return m.received[pieceIdx] != nil && m.received[pieceIdx][begin]
}

func (m *Manager) CountReceived(pieceIdx int) int {
    m.mu.Lock()
    defer m.mu.Unlock()
    return len(m.received[pieceIdx])
}

func (m *Manager) ClearBlocks(pieceIdx int) {
    m.mu.Lock()
    defer m.mu.Unlock()
    delete(m.received, pieceIdx)
}


func (m *Manager) Progress() float64 {
	if m.totalBytes == 0 {
		return 0
	}
	return float64(m.doneBytes.Load()) / float64(m.totalBytes)
}