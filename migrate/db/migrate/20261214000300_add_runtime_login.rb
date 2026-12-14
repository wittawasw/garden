# Track sign-in requests and device codes separately for each runtime.
# Copy each host's existing login state to its default Codex instance.
class AddRuntimeLogin < ActiveRecord::Migration[8.0]
  def up
    change_table :host_runtimes do |t|
      t.boolean :login_requested, null: false, default: false
      t.string :login_status, :login_url, :login_code, null: false, default: ""
    end

    execute <<~SQL
      UPDATE host_runtimes
      SET login_requested = hosts.login_requested,
          login_status = hosts.login_status,
          login_url = hosts.login_url,
          login_code = hosts.login_code
      FROM hosts
      WHERE host_runtimes.host_id = hosts.id AND host_runtimes.name = 'codex'
    SQL
  end

  def down
    execute <<~SQL
      UPDATE hosts
      SET login_requested = r.login_requested,
          login_status = r.login_status,
          login_url = r.login_url,
          login_code = r.login_code
      FROM host_runtimes AS r
      WHERE r.host_id = hosts.id AND r.name = 'codex'
    SQL

    remove_columns :host_runtimes, :login_requested, :login_status, :login_url, :login_code
  end
end
