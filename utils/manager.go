package utils

import (
	"sync"
	"torrent/core"
)

type Manager struct {
    mu sync.Mutex
    done map[int]bool
    claimed map[int]bool
    total int
    peers []*PeerConn
}

func NewManager(torrent *core.TorrentMetaData) *Manager {
    n := len(torrent.Info.Pieces)
    return &Manager{
        done: make(map[int]bool, n),
        claimed: make(map[int]bool, n),
        total: n,
    }
}

func (m *Manager)MarkDone(idx int){
	m.mu.Lock()
	defer m.mu.Unlock()
	m.done[idx] = true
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