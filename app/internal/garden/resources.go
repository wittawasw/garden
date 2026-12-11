package garden

import "strconv"

type resourceLink struct {
	URL, Label string
}

type resourceRow struct {
	Name, URL, Details, Status string
}

type resourceFact struct {
	Label, Value string
}

type resourcePage struct {
	View, Title, Status, Empty string
	Back, Primary              resourceLink
	Rows                       []resourceRow
	Facts                      []resourceFact
	Method, Action, Submit     string
	Disabled                   bool
}

func (d viewData) resourcePage() resourcePage {
	switch d.Page {
	case "agents":
		p := resourcePage{View: "list", Title: "Agents", Empty: "No agents yet.", Primary: resourceLink{"/agents/new", "New Agent"}}
		for _, agent := range d.Agents {
			p.Rows = append(p.Rows, resourceRow{agent.Name, agentURL(agent.ID), runtimeLabel(agent.Runtime) + " · " + agent.Model, agentStatus(agent)})
		}
		return p
	case "agent-runtime":
		p := resourcePage{View: "new", Title: "New Agent", Back: resourceLink{"/agents", "Agents"}}
		if len(d.Runtimes) > 0 {
			p.Method, p.Action, p.Submit = "get", "/agents/new", "Continue"
		}
		return p
	case "provider-agent":
		return resourcePage{View: "new", Title: "New Provider-backed Agent", Back: resourceLink{"/agents/new", "New Agent"}, Action: "/assistant/agent", Submit: "Create agent", Disabled: len(d.Providers) == 0}
	case "agent-detail":
		agent := d.AgentEdit
		return resourcePage{
			View: "details", Title: agent.Name, Status: agentStatus(agent), Back: resourceLink{"/agents", "Agents"},
			Primary: resourceLink{"/agents/edit/" + strconv.FormatInt(agent.ID, 10), "Edit"},
			Facts:   []resourceFact{{"Runtime", runtimeLabel(agent.Runtime)}, {"Model", agent.Model}, {"Custom prompt", agent.Prompt}, {"Garden skills", agent.Managed}, {"Other installed skills", agent.Skills}},
		}
	case "agent":
		p := resourcePage{View: "new", Title: "New Agent", Back: resourceLink{"/agents", "Agents"}, Action: agentFormURL(d.AgentEdit), Submit: "Create agent", Disabled: len(d.Models) == 0}
		if d.AgentEdit.ID != 0 {
			p.View, p.Title, p.Submit = "edit", "Edit Agent", "Save agent"
			p.Back = resourceLink{agentURL(d.AgentEdit.ID), "Agent details"}
		}
		return p
	case "runtimes":
		p := resourcePage{View: "list", Title: "Runtimes", Empty: "No runtimes yet."}
		for _, runtime := range d.Runtimes {
			if runtime.Registered {
				p.Rows = append(p.Rows, resourceRow{runtime.Label, "/runtimes/" + runtime.Kind, "Garden server · " + runtime.Binary, runtimeStatus(runtime)})
			} else {
				p.Primary = resourceLink{"/runtimes/new", "New Runtime"}
			}
		}
		for _, runtime := range d.RegisteredRuntimes {
			p.Rows = append(p.Rows, resourceRow{runtime.Name, customRuntimeURL(runtime.ID), "Garden server · " + runtime.Executable, "Configured"})
		}
		p.Rows = append(p.Rows, d.HostedRuntimes...)
		return p
	case "runtime-detail":
		runtime := d.Runtime
		primary := resourceLink{"/agents/runtimes/" + runtime.Kind, "Edit"}
		if !runtime.Registered {
			primary.Label = "Add runtime"
		}
		return resourcePage{View: "details", Title: runtime.Label, Status: runtimeStatus(runtime), Back: resourceLink{"/runtimes", "Runtimes"}, Primary: primary, Facts: []resourceFact{{"Host", "Garden server"}, {"Executable", runtime.Binary}}}
	case "runtime":
		runtime := d.Runtime
		p := resourcePage{View: "new", Title: "Add " + runtime.Label, Back: resourceLink{"/runtimes/new", "New Runtime"}, Action: "/agents/runtimes/" + runtime.Kind, Submit: "Add runtime"}
		if runtime.Registered {
			p.View, p.Title, p.Submit = "edit", "Edit "+runtime.Label, "Save runtime"
			p.Back = resourceLink{"/runtimes/" + runtime.Kind, "Runtime details"}
		}
		return p
	case "new-runtime":
		return resourcePage{View: "new", Title: "New Runtime", Back: resourceLink{"/runtimes", "Runtimes"}, Method: "get", Action: "/runtimes/new", Submit: "Continue", Disabled: len(d.Runtimes) == 0}
	case "new-custom-runtime":
		return resourcePage{View: "new", Title: "New Runtime", Back: resourceLink{"/runtimes", "Runtimes"}, Action: "/runtimes", Submit: "Add runtime"}
	case "custom-runtime":
		runtime := d.CustomRuntime
		return resourcePage{View: "details", Title: runtime.Name, Status: "Configured", Back: resourceLink{"/runtimes", "Runtimes"}, Primary: resourceLink{customRuntimeURL(runtime.ID) + "/edit", "Edit"}, Facts: []resourceFact{{"Host", "Garden server"}, {"Executable", runtime.Executable}}}
	case "edit-runtime":
		url := customRuntimeURL(d.CustomRuntime.ID)
		return resourcePage{View: "edit", Title: "Edit Runtime", Back: resourceLink{url, "Runtime details"}, Action: url, Submit: "Save runtime"}
	case "providers":
		p := resourcePage{View: "list", Title: "Providers", Empty: "No providers yet.", Primary: resourceLink{"/settings/providers/new", "New Provider"}}
		for _, provider := range d.ProviderResources {
			p.Rows = append(p.Rows, resourceRow{provider.Name, providerURL(provider.ID), provider.Endpoint, providerStatus(provider)})
		}
		return p
	case "provider-detail":
		provider := d.Provider
		return resourcePage{View: "details", Title: provider.Name, Status: providerStatus(provider), Back: resourceLink{"/settings/providers", "Providers"}, Primary: resourceLink{providerURL(provider.ID) + "/edit", "Edit"}, Facts: []resourceFact{{"Base URL", provider.Endpoint}, {"Provider-backed agents", provider.Agents}}}
	case "new-provider":
		return resourcePage{View: "new", Title: "New Provider", Back: resourceLink{"/settings/providers", "Providers"}, Action: "/assistant/provider", Submit: "Add provider"}
	case "edit-provider":
		url := providerURL(d.Provider.ID)
		return resourcePage{View: "edit", Title: "Edit Provider", Back: resourceLink{url, "Provider details"}, Action: url, Submit: "Save provider"}
	case "skills":
		skill := d.Skill
		p := resourcePage{Back: resourceLink{"/skills", "Skills"}}
		switch d.SkillView {
		case "list":
			p = resourcePage{View: "list", Title: "Skills", Empty: "No skills yet.", Primary: resourceLink{"/skills/library/new", "New Skill"}}
			for _, skill := range d.Library {
				p.Rows = append(p.Rows, resourceRow{skill.Name, "/skills/" + skill.Name, skill.Description, skillStatus(skill)})
			}
		case "details":
			p.View, p.Title, p.Status = "details", skill.Name, skillStatus(skill)
			p.Facts = []resourceFact{{"Required project variables", skill.Required}, {"SKILL.md", skill.Manifest}}
			if !skill.Archived {
				p.Primary = resourceLink{"/skills/" + skill.Name + "/edit", "Edit"}
			}
		case "new":
			p.View, p.Title, p.Action, p.Submit = "new", "New Skill", "/skills", "Save skill"
		case "edit":
			url := "/skills/" + skill.Name
			p.View, p.Title, p.Action, p.Submit, p.Disabled = "edit", "Edit "+skill.Name, url, "Save skill", skill.Archived
			p.Back = resourceLink{url, "Skill details"}
		}
		return p
	case "mcp-new":
		return resourcePage{View: "new", Title: "Add MCP Connection", Back: resourceLink{"/settings/mcp", "MCP"}, Action: "/settings/mcp/new", Submit: "Add connection"}
	case "mcp-connection", "mcp-connection-edit":
		c := d.MCPConnection
		url := "/settings/mcp/connections/" + c.Name
		if d.Page == "mcp-connection-edit" {
			return resourcePage{View: "edit", Title: "Edit " + c.Name, Back: resourceLink{url, "MCP connection"}, Action: url, Submit: "Save settings"}
		}
		p := resourcePage{View: "details", Title: c.Name, Status: mcpStatus(c.Enabled), Back: resourceLink{"/settings/mcp", "MCP"}, Primary: resourceLink{url + "/edit", "Edit"}, Facts: []resourceFact{{"Endpoint", c.Endpoint}, {"Tool check", mcpToolCheck(c.ToolCheck)}}}
		if c.ToolCheck == "ok" && len(c.Tools) == 0 {
			p.Facts = append(p.Facts, resourceFact{"Tools", "No tools available."})
		}
		for _, tool := range c.Tools {
			p.Facts = append(p.Facts, resourceFact{tool.Name, tool.Description})
		}
		return p
	case "mcp-list", "mcp-detail", "mcp-edit":
		status := mcpStatus(d.MCPEnabled)
		const url = "/settings/mcp/internal"
		if d.Page == "mcp-list" {
			p := resourcePage{View: "list", Title: "MCP", Primary: resourceLink{"/settings/mcp/new", "Add MCP Connection"}, Rows: []resourceRow{{"Internal MCP", url, "Garden tools", status}}}
			for _, c := range d.MCPConnections {
				p.Rows = append(p.Rows, resourceRow{c.Name, "/settings/mcp/connections/" + c.Name, c.Endpoint + " · " + mcpToolCheck(c.ToolCheck), mcpStatus(c.Enabled)})
			}
			return p
		}
		if d.Page == "mcp-edit" {
			return resourcePage{View: "edit", Title: "Edit Internal MCP", Back: resourceLink{url, "MCP details"}, Action: url, Submit: "Save settings"}
		}
		p := resourcePage{View: "details", Title: "Internal MCP", Status: status, Back: resourceLink{"/settings/mcp", "MCP"}, Primary: resourceLink{url + "/edit", "Edit"}}
		for _, tool := range d.MCPTools {
			p.Facts = append(p.Facts, resourceFact{tool.Name, tool.Description})
		}
		return p
	}
	return resourcePage{}
}

func mcpStatus(enabled bool) string {
	if enabled {
		return "Enabled"
	}
	return "Disabled"
}

func agentURL(id int64) string          { return "/agents/" + strconv.FormatInt(id, 10) }
func providerURL(id int64) string       { return "/settings/providers/" + strconv.FormatInt(id, 10) }
func customRuntimeURL(id string) string { return "/runtimes/custom/" + id }

func agentStatus(agent agentProfile) string {
	if agent.Archived {
		return "Archived"
	}
	return "Active"
}

func runtimeStatus(runtime runtimeView) string {
	if runtime.Registered {
		return "Configured"
	}
	return "Setup needed"
}

func skillStatus(skill librarySkill) string {
	if skill.Archived {
		return "Archived"
	}
	if skill.Exposed {
		return "Available in local Codex"
	}
	return "Active"
}

func providerStatus(provider providerResource) string {
	if provider.HasKey {
		return "API key saved"
	}
	return "No API key"
}

func mcpToolCheck(check string) string {
	switch check {
	case "":
		return "Tools haven't been checked."
	case "ok":
		return "Tools refreshed."
	default:
		return check
	}
}
