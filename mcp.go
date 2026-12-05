package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
)

type toolSchema struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	method      string
	path        string
}

func tool(name, description, method, path string, properties map[string]string, required ...string) toolSchema {
	fields := map[string]any{}
	for key, kind := range properties {
		fields[key] = map[string]string{"type": kind}
	}
	schema := map[string]any{"type": "object", "properties": fields, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	return toolSchema{name, description, schema, method, path}
}

var mcpTools = []toolSchema{
	tool("status", "Read desired plugins, deployed build, diagnostics, and operation history.", "GET", "/api/status", nil),
	tool("upstream", "Get the current stable release and clean source URLs, optionally for a specific release tag.", "GET", "/api/upstream", map[string]string{"tag": "string"}),
	tool("documentation", "Read the public plugin packaging and modification specification.", "GET", "/api/docs", nil),
	tool("health", "Check the managed gateway health and container metrics.", "GET", "/api/metrics", nil),
	tool("upload_plugin", "Install an independent base64-encoded plugin ZIP. New plugins are disabled.", "POST", "/api/plugins", map[string]string{"zip_base64": "string"}, "zip_base64"),
	tool("import_plugin", "Install a plugin from a public HTTPS ZIP, GitHub repository revision, or GitHub Release asset.", "POST", "/api/plugins/import", map[string]string{"url": "string", "repository": "string", "revision": "string", "release": "string", "asset": "string"}),
	tool("configure_plugin", "Update the desired enablement, version, order, and compatibility policy.", "PATCH", "/api/plugins/{id}", map[string]string{"id": "string", "enabled": "boolean", "policy": "string", "version": "string", "priority": "integer", "reset_priority": "boolean"}, "id"),
	tool("remove_plugin", "Uninstall a plugin from the desired source build while keeping persistent data.", "DELETE", "/api/plugins/{id}", map[string]string{"id": "string"}, "id"),
	tool("plugin_settings", "Get a plugin configuration schema and its non-password values.", "GET", "/api/plugins/{id}/config", map[string]string{"id": "string"}, "id"),
	tool("save_plugin_settings", "Write persistent plugin values. Supply null to remove a value.", "PUT", "/api/plugins/{id}/config", map[string]string{"id": "string", "values": "object"}, "id", "values"),
	tool("queue_build", "Queue a locked build for the selected stable release or the latest release.", "POST", "/api/builds", map[string]string{"tag": "string", "deploy": "boolean"}),
	tool("build", "Retrieve an Actions run, conflict report, and immutable image when available.", "GET", "/api/builds/{id}", map[string]string{"id": "string"}, "id"),
	tool("build_logs", "Retrieve available workflow logs for a build.", "GET", "/api/builds/{id}/logs", map[string]string{"id": "string"}, "id"),
	tool("deploy", "Deploy a successful locked build after database backup.", "POST", "/api/deployments", map[string]string{"build_id": "string", "deploy_at": "string"}, "build_id"),
	tool("cancel_deployment", "Cancel a deployment that is still queued.", "DELETE", "/api/deployments/{id}", map[string]string{"id": "string"}, "id"),
	tool("rollback", "Queue a schema-checked rollback to the previous successful image.", "POST", "/api/deployments/rollback", nil),
	tool("adoption", "Inspect or adopt the configured existing Compose installation.", "POST", "/api/adoption", map[string]string{"tag": "string", "inspect_only": "boolean"}, "tag", "inspect_only"),
	tool("automation", "Set official release and plugin change automation modes.", "PUT", "/api/settings", map[string]string{"update_mode": "string", "strategy": "string", "schedule": "string", "timezone": "string"}, "update_mode", "strategy"),
	tool("acknowledge_recovery", "After supervised recovery, clear a lock only if the specified recorded image is healthy.", "POST", "/api/recovery", map[string]string{"image": "string"}, "image"),
}

func (a API) mcp(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	publish := func(value any) { send(w, 200, map[string]any{"jsonrpc": "2.0", "id": input.ID, "result": value}) }
	fail := func(code int, message string) {
		send(w, 200, map[string]any{"jsonrpc": "2.0", "id": input.ID, "error": map[string]any{"code": code, "message": message}})
	}
	if err := decode(w, r, &input, 12<<20); err != nil || input.Version != "2.0" || input.Method == "" {
		fail(-32600, "invalid JSON-RPC request")
		return
	}
	if len(input.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	switch input.Method {
	case "initialize":
		publish(map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "sub2api-ops", "version": "0.1.0"}})
	case "ping":
		publish(map[string]any{})
	case "tools/list":
		publish(map[string]any{"tools": mcpTools})
	case "tools/call":
		var request struct {
			Name      string                     `json:"name"`
			Arguments map[string]json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(input.Params, &request); err != nil {
			fail(-32602, "invalid tool arguments")
			return
		}
		for _, entry := range mcpTools {
			if entry.Name != request.Name {
				continue
			}
			result, err := a.runTool(r, entry, request.Arguments)
			if err != nil {
				fail(-32602, err.Error())
				return
			}
			publish(result)
			return
		}
		fail(-32602, "unknown tool")
	default:
		fail(-32601, "method not found")
	}
}

func (a API) runTool(r *http.Request, t toolSchema, args map[string]json.RawMessage) (map[string]any, error) {
	route := t.path
	if strings.Contains(route, "{id}") {
		var id string
		if json.Unmarshal(args["id"], &id) != nil || !identifier.MatchString(id) && !digest.MatchString(id) {
			return nil, fmt.Errorf("invalid tool resource ID")
		}
		route = strings.ReplaceAll(route, "{id}", id)
		delete(args, "id")
	}
	if t.Name == "upstream" && len(args["tag"]) > 0 {
		var tag string
		if json.Unmarshal(args["tag"], &tag) != nil {
			return nil, fmt.Errorf("invalid release tag")
		}
		route += "?tag=" + url.QueryEscape(tag)
	}
	payload := []byte("{}")
	if t.Name == "save_plugin_settings" {
		payload = args["values"]
	} else if args != nil {
		payload, _ = json.Marshal(args)
	}
	request, err := http.NewRequestWithContext(r.Context(), t.method, route, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", r.Header.Get("Authorization"))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	a.routes(http.NotFoundHandler()).ServeHTTP(recorder, request)
	resp := recorder.Result()
	defer resp.Body.Close()
	result, _ := io.ReadAll(resp.Body)
	return map[string]any{"isError": resp.StatusCode >= 400, "content": []map[string]string{{"type": "text", "text": string(result)}}}, nil
}
