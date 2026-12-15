package egressnet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

func (m *Manager) checkResources(ctx context.Context, p Profile, owned bool, complete *bool) error {
	data, err := m.Commands.Run(ctx, nil, "ip", "-4", "-j", "rule", "show")
	if err != nil {
		return err
	}
	var rules []map[string]json.RawMessage
	if err := json.Unmarshal(data, &rules); err != nil {
		return err
	}
	seen := map[int]bool{}
	for _, rule := range rules {
		var priority int
		_ = json.Unmarshal(rule["priority"], &priority)
		if priority != 18080 && priority != 18081 {
			continue
		}
		if !owned || seen[priority] {
			return errors.New("gateway policy routing priority already occupied")
		}
		seen[priority] = true
		direction, other, table := "dst", "src", ReturnTable
		if priority == 18081 {
			direction, other, table = "src", "dst", RouteTable
		}
		if jsonText(rule[direction]) != p.AliasPrefix || (jsonText(rule[other]) != "all" && jsonText(rule[other]) != "") || jsonText(rule["table"]) != table {
			return errors.New("gateway policy routing rule conflicts")
		}
		for key := range rule {
			switch key {
			case "priority", "src", "dst", "table", "protocol":
			default:
				return fmt.Errorf("unsupported reserved routing rule attribute %s", key)
			}
		}
	}
	data, err = m.Commands.Run(ctx, nil, "ip", "-4", "-j", "route", "show", "table", "all")
	if err != nil {
		return err
	}
	var routes []map[string]json.RawMessage
	if err := json.Unmarshal(data, &routes); err != nil {
		return err
	}
	seenRoutes := map[string]bool{}
	for _, route := range routes {
		table := jsonText(route["table"])
		if table != RouteTable && table != ReturnTable {
			continue
		}
		if !owned {
			return errors.New("gateway private routing table already occupied")
		}
		seenRoutes[table] = true
		valid := jsonText(route["type"]) == "" || jsonText(route["type"]) == "unicast"
		if table == RouteTable {
			valid = valid && jsonText(route["dst"]) == "default" && jsonText(route["dev"]) == p.WAN && jsonText(route["gateway"]) == p.Router
		} else {
			valid = valid && jsonText(route["dst"]) == p.AliasPrefix && jsonText(route["dev"]) == Interface && jsonText(route["gateway"]) == ""
		}
		if !valid {
			return errors.New("gateway private routing table contains an unrelated route")
		}
		for key := range route {
			switch key {
			case "table", "type", "dst", "dev", "gateway", "protocol", "scope", "flags":
			default:
				return fmt.Errorf("unsupported reserved route attribute %s", key)
			}
		}
	}
	data, err = m.Commands.Run(ctx, nil, "ip", "-d", "-j", "link", "show")
	if err != nil {
		return err
	}
	var links []struct {
		Name  string `json:"ifname"`
		Alias string `json:"ifalias"`
		Info  struct {
			Kind string `json:"info_kind"`
		} `json:"linkinfo"`
	}
	if err := json.Unmarshal(data, &links); err != nil {
		return err
	}
	wan := false
	wireguard := false
	for _, link := range links {
		if link.Name == p.WAN {
			wan = true
		}
		if link.Name == Interface && (!owned || link.Alias != Owner || link.Info.Kind != "wireguard") {
			return errors.New("gateway WireGuard interface is already occupied")
		}
		if link.Name == Interface {
			wireguard = true
		}
	}
	if !wan {
		return errors.New("configured gateway WAN interface does not exist")
	}
	if complete != nil {
		*complete = wireguard && seen[18080] && seen[18081] && seenRoutes[RouteTable] && seenRoutes[ReturnTable]
	}
	if !p.Active {
		return nil
	}
	data, err = m.Commands.Run(ctx, nil, "sysctl", "-n", "net.ipv4.ip_forward")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(data)) != "1" {
		return errors.New("gateway prerequisite net.ipv4.ip_forward=1 is missing")
	}
	data, err = m.Commands.Run(ctx, nil, "ip", "-4", "-j", "addr", "show", "dev", p.WAN)
	if err != nil {
		return err
	}
	var addresses []struct {
		Info []struct {
			Local string `json:"local"`
		} `json:"addr_info"`
	}
	if err := json.Unmarshal(data, &addresses); err != nil {
		return err
	}
	bound := map[string]bool{}
	for _, link := range addresses {
		for _, ip := range link.Info {
			bound[ip.Local] = true
		}
	}
	for _, source := range p.Sources {
		if !bound[source.GuestIP] {
			return errors.New("active gateway SNAT guest address is not bound on its WAN interface")
		}
	}
	return nil
}

func jsonText(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) == nil {
		return value
	}
	return string(raw)
}
