# Track each installation's operation ID, deadline, lease, and retry count so
# Garden can detect stalled installs and retry transient failures.
class TrackRuntimeInstalls < ActiveRecord::Migration[8.0]
  def up
    change_table :host_runtimes do |t|
      t.string :operation, null: false, default: ""
      t.integer :deadline, :lease, :retries, null: false, default: 0
    end

    # Older workers cannot renew an installation lease.
    execute <<~SQL
      UPDATE host_runtimes
      SET setup_status = 'Timed out'
      WHERE setup_status = 'Installing' AND NOT install_requested
    SQL

    execute <<~SQL
      UPDATE host_runtimes
      SET setup_status = 'Pending', operation = hex(randomblob(16)), deadline = unixepoch() + 300
      WHERE install_requested
    SQL
  end

  def down
    remove_columns :host_runtimes, :operation, :deadline, :lease, :retries
  end
end
