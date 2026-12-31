package recoveryedge

import "time"

type Listener struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Port    uint32 `json:"port"`
}
type Challenge struct {
	ID         string     `json:"id"`
	Cluster    string     `json:"cluster"`
	Operation  string     `json:"operation"`
	Generation int64      `json:"generation"`
	Plan       string     `json:"plan"`
	Edge       string     `json:"edge"`
	Nonce      string     `json:"nonce"`
	Expires    time.Time  `json:"expires"`
	LDS        string     `json:"lds"`
	CDS        string     `json:"cds"`
	Listeners  []Listener `json:"listeners"`
	Clusters   []string   `json:"clusters"`
}
type Observation struct {
	Challenge  Challenge  `json:"challenge"`
	ObservedAt time.Time  `json:"observedAt"`
	Addresses  []string   `json:"addresses"`
	LDS        string     `json:"lds"`
	CDS        string     `json:"cds"`
	Listeners  []Listener `json:"listeners"`
	Clusters   []string   `json:"clusters"`
}
