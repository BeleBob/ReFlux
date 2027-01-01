package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"
)

// JSON output for the CLI and the fleet: separate structures built from
// what the text commands already gather. Nothing here marshals Client or
// any other config struct: URLs, keys, contexts, backup documents,
// Telegram accounts, boards and channel ids never reach the output.
//
//	reflux list --json     {host, ok, error, clients:[{name, transport, docs,
//	                        access, node, client, down_bytes, up_bytes, note}]}
//	reflux status --json   status text plus host_metrics and egress
//	reflux doctor --json   {host, ok, warnings, problems,
//	                        findings:[{key, level, text, sig}]}
//	reflux version --json  {version, commit, json:1}
//	reflux hosts --json    fleet config plus each host's version
//	reflux --all <json>    {hosts:[...]}; a failed host is {host, ok:false, error}

const jsonSchema = 1

type jsonHostError struct {
	Host  string `json:"host"`
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

type jsonList struct {
	Host    string           `json:"host"`
	OK      bool             `json:"ok"`
	Error   string           `json:"error"`
	Clients []jsonListClient `json:"clients"`
}

type jsonListClient struct {
	Name      string `json:"name"`
	Transport string `json:"transport"`
	Docs      int    `json:"docs"`
	Access    string `json:"access"`
	Node      string `json:"node"`
	Client    string `json:"client"`
	DownBytes uint64 `json:"down_bytes"`
	UpBytes   uint64 `json:"up_bytes"`
	Note      string `json:"note"`
}

type jsonStatus struct {
	Host        string           `json:"host"`
	OK          bool             `json:"ok"`
	Error       string           `json:"error"`
	HostMetrics *jsonHostMetrics `json:"host_metrics,omitempty"`
	Egress      *jsonEgress      `json:"egress,omitempty"`
	Clients     []jsonListClient `json:"clients"`
}

type jsonHostMetrics struct {
	CPUPercent     float64    `json:"cpu_percent"`
	Load1          float64    `json:"load1"`
	Load5          float64    `json:"load5"`
	Load15         float64    `json:"load15"`
	CPUs           int        `json:"cpus"`
	MemPercent     float64    `json:"mem_percent"`
	MemUsedBytes   uint64     `json:"mem_used_bytes"`
	MemTotalBytes  uint64     `json:"mem_total_bytes"`
	SwapUsedBytes  uint64     `json:"swap_used_bytes"`
	SwapTotalBytes uint64     `json:"swap_total_bytes"`
	TempC          float64    `json:"temp_c,omitempty"`
	UptimeSeconds  int64      `json:"uptime_seconds"`
	Disks          []jsonDisk `json:"disks"`
	Network        jsonNet    `json:"network"`
	Top            []jsonProc `json:"top,omitempty"`
}

type jsonDisk struct {
	Mount      string  `json:"mount"`
	UsedBytes  uint64  `json:"used_bytes"`
	TotalBytes uint64  `json:"total_bytes"`
	Percent    float64 `json:"percent"`
}

type jsonNet struct {
	LanRxBps    float64 `json:"lan_rx_bps"`
	LanTxBps    float64 `json:"lan_tx_bps"`
	EgressRxBps float64 `json:"egress_rx_bps"`
	EgressTxBps float64 `json:"egress_tx_bps"`
}

type jsonProc struct {
	Name       string  `json:"name"`
	PID        int     `json:"pid"`
	CPUPercent float64 `json:"cpu_percent"`
}

type jsonEgress struct {
	Container string        `json:"container"`
	Status    *egressStatus `json:"status,omitempty"`
	Tunnels   []jsonTunnel  `json:"tunnels,omitempty"`
}

type jsonTunnel struct {
	Iface     string `json:"iface"`
	Handshake string `json:"handshake,omitempty"`
	RxBytes   uint64 `json:"rx_bytes"`
	TxBytes   uint64 `json:"tx_bytes"`
}

type jsonDoctor struct {
	Host     string        `json:"host"`
	OK       bool          `json:"ok"`
	Warnings int           `json:"warnings"`
	Problems int           `json:"problems"`
	Findings []jsonFinding `json:"findings"`
}

type jsonFinding struct {
	Key   string `json:"key"`
	Level string `json:"level"`
	Text  string `json:"text"`
	Sig   string `json:"sig"`
}

type jsonVersion struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	JSON    int    `json:"json"`
}

type jsonHostVersion struct {
	Host    string `json:"host"`
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
	Version string `json:"version,omitempty"`
	Commit  string `json:"commit,omitempty"`
}

type jsonAll struct {
	Hosts []any `json:"hosts"`
}

func emitJSON(w io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func cmdVersionJSON(stdout io.Writer) error {
	return emitJSON(stdout, jsonVersion{Version: version(), Commit: commit(), JSON: jsonSchema})
}

// jsonClientList builds the list items from the same reads as printClients.
func jsonClientList(s Store, states map[string]string) ([]jsonListClient, error) {
	clients, err := s.List()
	if err != nil {
		return nil, err
	}
	out := make([]jsonListClient, 0, len(clients))
	if len(clients) == 0 {
		return out, nil
	}
	live := nodeStatuses(s, clients)
	seen := s.lastSeen()
	now := time.Now()
	for _, c := range clients {
		node := states["reflux-node-"+c.Name]
		if node == "" {
			node = "not running"
		}
		client, down, up := "-", uint64(0), uint64(0)
		if st, ok := live[c.Name]; ok {
			client = "offline"
			if t := seen[c.Name]; !t.IsZero() {
				client = "offline, " + durationIn(langEN, now.Sub(t)) + " ago"
			}
			if st.Connected {
				client = "online"
			}
			down, up = st.BytesOut, st.BytesIn
		}
		out = append(out, jsonListClient{
			Name:      c.Name,
			Transport: c.Transport,
			Docs:      len(c.Docs()),
			Access:    accessText(c, now),
			Node:      node,
			Client:    client,
			DownBytes: down,
			UpBytes:   up,
			Note:      c.Note,
		})
	}
	return out, nil
}

func cmdListJSON(s Store, host string, stdout io.Writer) error {
	res := jsonList{Host: host, OK: true, Clients: []jsonListClient{}}
	clients, err := jsonClientList(s, containerStates())
	if err != nil {
		res.OK, res.Error = false, err.Error()
	} else {
		res.Clients = clients
	}
	if werr := emitJSON(stdout, res); werr != nil {
		return werr
	}
	return err
}

func buildHostMetrics(h hostNow) *jsonHostMetrics {
	m := &jsonHostMetrics{
		CPUPercent:     h.Point.CPU,
		Load1:          h.Load[0],
		Load5:          h.Load[1],
		Load15:         h.Load[2],
		CPUs:           h.CPUs,
		MemPercent:     h.Point.Mem,
		MemUsedBytes:   h.Mem.Used(),
		MemTotalBytes:  h.Mem.Total,
		SwapTotalBytes: h.Mem.SwapTotal,
		TempC:          h.Point.TempC,
		UptimeSeconds:  int64(h.Uptime / time.Second),
		Disks:          []jsonDisk{},
		Network: jsonNet{
			LanRxBps:    h.Point.LanRx,
			LanTxBps:    h.Point.LanTx,
			EgressRxBps: h.Point.EgRx,
			EgressTxBps: h.Point.EgTx,
		},
	}
	if h.Mem.SwapFree <= h.Mem.SwapTotal {
		m.SwapUsedBytes = h.Mem.SwapTotal - h.Mem.SwapFree
	}
	for _, d := range h.Disks {
		m.Disks = append(m.Disks, jsonDisk{Mount: d.Mount, UsedBytes: d.Used, TotalBytes: d.Total, Percent: d.Percent()})
	}
	for _, p := range h.Top {
		m.Top = append(m.Top, jsonProc{Name: p.Name, PID: p.PID, CPUPercent: p.Percent})
	}
	return m
}

func cmdStatusJSON(s Store, host string, stdout io.Writer) error {
	states := containerStates()
	egressState := states["reflux-egress"]
	if egressState == "" {
		egressState = "not running"
	}
	e := &jsonEgress{Container: egressState}
	if st, err := readEgressStatus(); err == nil {
		e.Status = &st
	}
	if tunnels := readTunnels(); len(tunnels) > 0 {
		e.Tunnels = make([]jsonTunnel, 0, len(tunnels))
		for _, t := range tunnels {
			jt := jsonTunnel{Iface: t.Iface, RxBytes: t.Rx, TxBytes: t.Tx}
			if !t.Handshake.IsZero() {
				jt.Handshake = t.Handshake.Format(time.RFC3339)
			}
			e.Tunnels = append(e.Tunnels, jt)
		}
	}
	res := jsonStatus{
		Host:        host,
		OK:          true,
		Egress:      e,
		Clients:     []jsonListClient{},
		HostMetrics: buildHostMetrics(measureHost(measureWindow)),
	}
	clients, err := jsonClientList(s, states)
	if err != nil {
		res.OK, res.Error = false, err.Error()
	} else {
		res.Clients = clients
	}
	if werr := emitJSON(stdout, res); werr != nil {
		return werr
	}
	return err
}

func cmdDoctorJSON(s Store, host string, stdout io.Writer) error {
	fs := runChecks(s)
	warns, fails := count(fs)
	res := jsonDoctor{
		Host:     host,
		OK:       fails == 0,
		Warnings: warns,
		Problems: fails,
		Findings: make([]jsonFinding, 0, len(fs)),
	}
	for _, f := range fs {
		res.Findings = append(res.Findings, jsonFinding{
			Key:   f.Key,
			Level: f.Level.String(),
			Text:  f.text(langEN),
			Sig:   f.Sig,
		})
	}
	if err := emitJSON(stdout, res); err != nil {
		return err
	}
	if fails > 0 {
		return fmt.Errorf("%d problem(s) found", fails)
	}
	return nil
}

// failHostJSON prints the minimal error object for a host that did not
// answer or did not produce JSON, and returns the error.
func failHostJSON(stdout io.Writer, h fleetHost, stderr []byte, sshErr error, hadOutput bool) error {
	e := classifyRemoteFailure(stderr, sshErr, hadOutput)
	_ = emitJSON(stdout, jsonHostError{Host: h.Name, OK: false, Error: e.Error()})
	return fmt.Errorf("host %s: %w", h.Name, e)
}

// runHostJSON runs a JSON command on one fleet host and rewrites the host
// field to the fleet name.
func runHostJSON(h fleetHost, cmd string, stdout io.Writer) error {
	out, errb, sshErr := captureFleetCommand(h, cmd, []string{"--json"})
	raw := bytes.TrimSpace(out)
	decode := func(v any) bool {
		return len(raw) > 0 && raw[0] == '{' && json.Unmarshal(raw, v) == nil
	}
	switch cmd {
	case "list":
		var item jsonList
		if !decode(&item) {
			return failHostJSON(stdout, h, errb, sshErr, len(raw) > 0)
		}
		item.Host = h.Name
		if item.Clients == nil {
			item.Clients = []jsonListClient{}
		}
		if err := emitJSON(stdout, item); err != nil {
			return err
		}
		if item.Error != "" {
			return errors.New(item.Error)
		}
		if !item.OK {
			return fmt.Errorf("host %s failed", h.Name)
		}
		return nil
	case "status":
		var item jsonStatus
		if !decode(&item) {
			return failHostJSON(stdout, h, errb, sshErr, len(raw) > 0)
		}
		item.Host = h.Name
		if item.Clients == nil {
			item.Clients = []jsonListClient{}
		}
		if err := emitJSON(stdout, item); err != nil {
			return err
		}
		if item.Error != "" {
			return errors.New(item.Error)
		}
		if !item.OK {
			return fmt.Errorf("host %s failed", h.Name)
		}
		return nil
	case "doctor":
		var item jsonDoctor
		if !decode(&item) {
			return failHostJSON(stdout, h, errb, sshErr, len(raw) > 0)
		}
		item.Host = h.Name
		if item.Findings == nil {
			item.Findings = []jsonFinding{}
		}
		if err := emitJSON(stdout, item); err != nil {
			return err
		}
		if item.Problems > 0 {
			return fmt.Errorf("%d problem(s) found", item.Problems)
		}
		if !item.OK {
			return fmt.Errorf("host %s failed", h.Name)
		}
		return nil
	case "version":
		var v jsonVersion
		if !decode(&v) || v.JSON != jsonSchema || v.Version == "" {
			return failHostJSON(stdout, h, errb, sshErr, len(raw) > 0)
		}
		return emitJSON(stdout, v)
	}
	return fmt.Errorf("%s does not support --json", cmd)
}

// runAllJSON polls every host in parallel and prints {hosts:[...]}. A host
// that fails is {host, ok:false, error}; the command exits non-zero when
// any host failed or doctor found problems.
func runAllJSON(cfg fleetConfig, cmd string, stdout io.Writer) error {
	if cmd == "version" {
		probes := probeFleetHosts(cfg)
		items := make([]any, 0, len(probes))
		var firstErr error
		for _, p := range probes {
			item := jsonHostVersion{Host: p.host.Name, OK: p.err == nil}
			if p.err != nil {
				item.Error = p.err.Error()
				if firstErr == nil {
					firstErr = fmt.Errorf("host %s: %w", p.host.Name, p.err)
				}
			} else {
				item.Version, item.Commit = p.ver.Version, p.ver.Commit
			}
			items = append(items, item)
		}
		if err := emitJSON(stdout, jsonAll{Hosts: items}); err != nil {
			return err
		}
		return firstErr
	}
	results := queryFleetJSON(cfg, cmd, nil)
	items := make([]any, 0, len(results))
	var firstErr error
	totalProblems := 0
	for _, r := range results {
		raw := bytes.TrimSpace(r.out)
		decoded := len(raw) > 0 && raw[0] == '{'
		switch cmd {
		case "list":
			var item jsonList
			if !decoded || json.Unmarshal(raw, &item) != nil {
				e := classifyRemoteFailure(r.stderr, r.err, len(raw) > 0)
				items = append(items, jsonHostError{Host: r.host.Name, OK: false, Error: e.Error()})
				if firstErr == nil {
					firstErr = fmt.Errorf("host %s: %w", r.host.Name, e)
				}
				continue
			}
			if !item.OK {
				e := item.Error
				if e == "" {
					e = classifyRemoteFailure(r.stderr, r.err, true).Error()
				}
				items = append(items, jsonHostError{Host: r.host.Name, OK: false, Error: e})
				if firstErr == nil {
					firstErr = fmt.Errorf("host %s: %s", r.host.Name, e)
				}
				continue
			}
			item.Host = r.host.Name
			if item.Clients == nil {
				item.Clients = []jsonListClient{}
			}
			items = append(items, item)
		case "status":
			var item jsonStatus
			if !decoded || json.Unmarshal(raw, &item) != nil {
				e := classifyRemoteFailure(r.stderr, r.err, len(raw) > 0)
				items = append(items, jsonHostError{Host: r.host.Name, OK: false, Error: e.Error()})
				if firstErr == nil {
					firstErr = fmt.Errorf("host %s: %w", r.host.Name, e)
				}
				continue
			}
			if !item.OK {
				e := item.Error
				if e == "" {
					e = classifyRemoteFailure(r.stderr, r.err, true).Error()
				}
				items = append(items, jsonHostError{Host: r.host.Name, OK: false, Error: e})
				if firstErr == nil {
					firstErr = fmt.Errorf("host %s: %s", r.host.Name, e)
				}
				continue
			}
			item.Host = r.host.Name
			if item.Clients == nil {
				item.Clients = []jsonListClient{}
			}
			items = append(items, item)
		case "doctor":
			var item jsonDoctor
			if !decoded || json.Unmarshal(raw, &item) != nil {
				e := classifyRemoteFailure(r.stderr, r.err, len(raw) > 0)
				items = append(items, jsonHostError{Host: r.host.Name, OK: false, Error: e.Error()})
				if firstErr == nil {
					firstErr = fmt.Errorf("host %s: %w", r.host.Name, e)
				}
				continue
			}
			item.Host = r.host.Name
			if item.Findings == nil {
				item.Findings = []jsonFinding{}
			}
			items = append(items, item)
			totalProblems += item.Problems
			if !item.OK && firstErr == nil {
				firstErr = fmt.Errorf("host %s failed", r.host.Name)
			}
		}
	}
	if err := emitJSON(stdout, jsonAll{Hosts: items}); err != nil {
		return err
	}
	if totalProblems > 0 {
		return fmt.Errorf("%d problem(s) found", totalProblems)
	}
	return firstErr
}
