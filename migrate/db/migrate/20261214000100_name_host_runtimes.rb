# Give each runtime a unique name on its host so multiple instances can share a type.
# Existing runtimes use their type as the default name.
class NameHostRuntimes < ActiveRecord::Migration[8.0]
  def up
    add_column :host_runtimes, :name, :string, null: false, default: ""
    execute "UPDATE host_runtimes SET name = kind"

    remove_index :host_runtimes, [:host_id, :kind]
    add_index :host_runtimes, [:host_id, :name], unique: true
  end

  def down
    # The previous schema supports only the default instance of each kind.
    execute "DELETE FROM host_runtimes WHERE name <> kind"

    remove_index :host_runtimes, [:host_id, :name]
    add_index :host_runtimes, [:host_id, :kind], unique: true
    remove_column :host_runtimes, :name
  end
end
