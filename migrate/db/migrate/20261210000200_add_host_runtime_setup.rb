class AddHostRuntimeSetup < ActiveRecord::Migration[8.0]
  def change
    add_column :host_runtimes, :install_requested, :boolean, null: false, default: false
    add_column :host_runtimes, :setup_status, :text, null: false, default: ""
    add_column :host_runtimes, :auth_mode, :string, null: false, default: "runtime"
  end
end
