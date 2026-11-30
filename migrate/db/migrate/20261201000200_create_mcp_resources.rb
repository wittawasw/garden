class CreateMcpResources < ActiveRecord::Migration[8.0]
  def change
    create_table :mcp_resources, id: false do |t|
      t.string :name, primary_key: true
      t.boolean :enabled, null: false, default: true
    end
    reversible do |dir|
      dir.up { execute "INSERT INTO mcp_resources(name) VALUES('internal')" }
    end
  end
end
