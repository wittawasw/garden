# Link past attempts to their host's default runtime for the agent type.
# Allow concurrent attempts across instances, with one running attempt per instance.
class AssignAttemptsToRuntimes < ActiveRecord::Migration[8.0]
  def up
    add_reference :attempts, :runtime, foreign_key: { to_table: :host_runtimes }

    execute <<~SQL
      UPDATE attempts
      SET runtime_id = r.id
      FROM intents i JOIN host_runtimes r ON r.name = i.agent
      WHERE attempts.intent_id = i.id AND attempts.host_id = r.host_id
    SQL

    remove_index :attempts, name: :one_running
    add_index :attempts, :runtime_id, unique: true,
              where: "status = 'running'", name: :one_running_per_runtime
  end

  def down
    if select_value("SELECT COUNT(*) FROM attempts WHERE status = 'running'") > 1
      raise ActiveRecord::MigrationError, "Wait for concurrent attempts to finish before rolling back"
    end

    remove_index :attempts, name: :one_running_per_runtime
    remove_reference :attempts, :runtime, foreign_key: { to_table: :host_runtimes }
    add_index :attempts, "(1)", unique: true, where: "status = 'running'", name: :one_running
  end
end
