class AddMcpToolDiscovery < ActiveRecord::Migration[8.0]
  def change
    add_column :mcp_resources, :tools_json, :text, default: "[]", null: false
    add_column :mcp_resources, :tool_check, :string, default: "", null: false
  end
end
