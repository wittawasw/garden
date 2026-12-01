class AddMcpConnectionEndpoint < ActiveRecord::Migration[8.0]
  def change
    add_column :mcp_resources, :endpoint, :string
  end
end
