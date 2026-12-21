package app

import (
	"strings"
	"testing"
)

func TestParseSubscription_ClashYAML(t *testing.T) {
	raw := `
proxies:
  - name: hk-vless
    type: vless
    server: hk.example.com
    port: 443
    uuid: 11111111-1111-1111-1111-111111111111
    sni: hk.example.com
  - name: hy2-node
    type: hysteria2
    server: hy2.example.com
    port: 8443
    password: pass123
`
	result := parseSubscription(raw)
	if len(result.nodes) != 2 {
		t.Fatalf("expected 2 nodes, got %d, warnings=%v", len(result.nodes), result.warnings)
	}
}

func TestParseSubscription_UnknownTypeFallback(t *testing.T) {
	raw := `
proxies:
  - name: unknown-a
    type: unknownproto
    server: x.example.com
    port: 8080
    username: u
    password: p
`
	result := parseSubscription(raw)
	if len(result.nodes) != 1 {
		t.Fatalf("expected 1 fallback node, got %d", len(result.nodes))
	}
	node := result.nodes[0]
	if node["compat_fallback"] != true {
		t.Fatalf("expected compat_fallback=true, got %v", node["compat_fallback"])
	}
	if node["compat_origin_type"] != "unknownproto" {
		t.Fatalf("expected compat_origin_type=unknownproto, got %v", node["compat_origin_type"])
	}
	if tag, _ := node["tag"].(string); tag == "" || !strings.HasPrefix(tag, "[fallback]") {
		t.Fatalf("expected fallback tag prefix, got %v", node["tag"])
	}
}

func TestParseNodeLine_Hysteria2PreservesTLSAndPortHopping(t *testing.T) {
	node, err := parseNodeLine("hysteria2://secret@hy.example.com:443?sni=front.example.com&insecure=1&mport=20000-30000,40000#hy2-node")
	if err != nil {
		t.Fatalf("parse hysteria2 node: %v", err)
	}
	tls := getMap(node, "tls")
	if tls["enabled"] != true {
		t.Fatalf("hysteria2 TLS should be enabled, got %v", tls)
	}
	if got := mustStr(tls["server_name"]); got != "front.example.com" {
		t.Fatalf("hysteria2 SNI should be preserved, got %q", got)
	}
	if tls["insecure"] != true {
		t.Fatalf("hysteria2 insecure=1 should be preserved, got %v", tls["insecure"])
	}
	ports := getSlice(node, "server_ports")
	if len(ports) != 2 || mustStr(ports[0]) != "20000:30000" || mustStr(ports[1]) != "40000:40000" {
		t.Fatalf("unexpected hysteria2 server_ports: %#v", ports)
	}
}

func TestParseNodeLine_VLESSSupportsInsecureQuery(t *testing.T) {
	node, err := parseNodeLine("vless://11111111-1111-1111-1111-111111111111@vless.example.com:443?security=tls&sni=front.example.com&insecure=1&fp=chrome&type=tcp#vless-node")
	if err != nil {
		t.Fatalf("parse vless node: %v", err)
	}
	tls := getMap(node, "tls")
	if tls["insecure"] != true {
		t.Fatalf("vless insecure=1 should be preserved, got %v", tls["insecure"])
	}
	if got := mustStr(tls["server_name"]); got != "front.example.com" {
		t.Fatalf("vless SNI should be preserved, got %q", got)
	}
}

func TestParseNodeLine_VLESSWSStripsFlowAndParsesEarlyData(t *testing.T) {
	raw := "vless://11111111-1111-1111-1111-111111111111@vless.example.com:443?security=tls&sni=cdn.example.com&fp=chrome&type=ws&host=cdn.example.com&path=%2Fws%3Fed%3D2048&flow=xtls-rprx-vision#vless-ws"
	node, err := parseNodeLine(raw)
	if err != nil {
		t.Fatalf("parse vless ws node: %v", err)
	}
	if _, hasFlow := node["flow"]; hasFlow {
		t.Fatalf("flow must be stripped for ws transport, got %#v", node["flow"])
	}
	tr := getMap(node, "transport")
	if mustStr(tr["type"]) != "ws" {
		t.Fatalf("expected transport type ws, got %q", mustStr(tr["type"]))
	}
	if mustStr(tr["path"]) != "/ws" {
		t.Fatalf("expected normalized ws path /ws, got %q", mustStr(tr["path"]))
	}
	if int(toFloat(tr["max_early_data"])) != 2048 {
		t.Fatalf("expected max_early_data 2048, got %#v", tr["max_early_data"])
	}
	if mustStr(tr["early_data_header_name"]) != "Sec-WebSocket-Protocol" {
		t.Fatalf("expected early_data_header_name Sec-WebSocket-Protocol, got %q", mustStr(tr["early_data_header_name"]))
	}
	headers := getMap(tr, "headers")
	if mustStr(headers["Host"]) != "cdn.example.com" {
		t.Fatalf("expected ws Host cdn.example.com, got %q", mustStr(headers["Host"]))
	}
}

func TestParseClashYAMLSubscription_VLESSWithWS(t *testing.T) {
	yamlContent := `
proxies:
  - name: vless-ws-clash
    type: vless
    server: example.com
    port: 443
    uuid: 11111111-1111-1111-1111-111111111111
    tls: true
    servername: sni.example.com
    client-fingerprint: chrome
    flow: xtls-rprx-vision
    network: ws
    ws-opts:
      path: /ws?ed=2048
      headers:
        Host: ws.example.com
`
	nodes, warnings := parseClashYAMLSubscription(yamlContent)
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %#v", warnings)
	}
	if len(nodes) != 1 {
		t.Fatalf("expected 1 node, got %d", len(nodes))
	}
	node := nodes[0]
	if _, hasFlow := node["flow"]; hasFlow {
		t.Fatalf("flow must be omitted on ws transport, got %#v", node["flow"])
	}
	tr := getMap(node, "transport")
	if mustStr(tr["type"]) != "ws" || mustStr(tr["path"]) != "/ws" {
		t.Fatalf("unexpected transport: %#v", tr)
	}
	if int(toFloat(tr["max_early_data"])) != 2048 {
		t.Fatalf("expected max_early_data 2048, got %#v", tr["max_early_data"])
	}
	if mustStr(getMap(tr, "headers")["Host"]) != "ws.example.com" {
		t.Fatalf("unexpected ws headers: %#v", tr["headers"])
	}
	tls := getMap(node, "tls")
	if mustStr(tls["server_name"]) != "sni.example.com" {
		t.Fatalf("unexpected sni: %#v", tls)
	}
	if mustStr(getMap(tls, "utls")["fingerprint"]) != "chrome" {
		t.Fatalf("expected utls fingerprint chrome, got %#v", tls["utls"])
	}
}

func TestParseManualNodeInput_SupportsMihomoYAMLListAndSingleObject(t *testing.T) {
	listYAML := `
- name: mihomo-list-node
  type: vless
  server: list.example.com
  port: 443
  uuid: 11111111-1111-1111-1111-111111111111
  tls: true
  network: ws
  ws-opts:
    path: /ws
    headers:
      Host: list.example.com
`
	resList := parseManualNodeInput(listYAML)
	nodesList := getSlice(resList, "nodes")
	if len(nodesList) != 1 {
		t.Fatalf("expected 1 node from YAML list, got %#v", resList)
	}
	n1, _ := nodesList[0].(map[string]any)
	if mustStr(n1["tag"]) != "mihomo-list-node" || mustStr(getMap(n1, "transport")["type"]) != "ws" {
		t.Fatalf("unexpected parsed YAML list node: %#v", n1)
	}

	singleYAML := `
name: mihomo-single-node
type: trojan
server: single.example.com
port: 443
password: secret
sni: single.example.com
`
	resSingle := parseManualNodeInput(singleYAML)
	nodesSingle := getSlice(resSingle, "nodes")
	if len(nodesSingle) != 1 {
		t.Fatalf("expected 1 node from single YAML object, got %#v", resSingle)
	}
	n2, _ := nodesSingle[0].(map[string]any)
	if mustStr(n2["tag"]) != "mihomo-single-node" || mustStr(n2["type"]) != "trojan" {
		t.Fatalf("unexpected parsed single YAML node: %#v", n2)
	}
}
