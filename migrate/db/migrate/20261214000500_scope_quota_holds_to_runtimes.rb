# Allow a quota hold to pause one runtime instance while others keep working.
class ScopeQuotaHoldsToRuntimes < ActiveRecord::Migration[8.0]
  def up
    create_table :runtime_holds do |t|
      t.string :runtime, null: false
      t.integer :runtime_id, null: false, default: 0
      t.integer :retry_at, null: false
      t.text :model, null: false
    end

    # A runtime ID of zero keeps existing holds global.
    execute <<~SQL
      INSERT INTO runtime_holds (runtime, retry_at, model)
      SELECT runtime, retry_at, model FROM codex_quota_holds
    SQL
    drop_table :codex_quota_holds
    rename_table :runtime_holds, :codex_quota_holds
    add_index :codex_quota_holds, [:runtime, :runtime_id], unique: true
  end

  def down
    create_table :global_holds, id: false do |t|
      t.string :runtime, primary_key: true, null: false
      t.integer :retry_at, null: false
      t.text :model, null: false
    end

    # Keep the manual hold or the latest scheduled reset for each runtime type.
    execute <<~SQL
      INSERT INTO global_holds (runtime, retry_at, model)
      SELECT runtime, retry_at, model FROM (
        SELECT *, row_number() OVER (
          PARTITION BY runtime ORDER BY retry_at = 0 DESC, retry_at DESC, runtime_id
        ) AS priority
        FROM codex_quota_holds
      )
      WHERE priority = 1
    SQL
    drop_table :codex_quota_holds
    rename_table :global_holds, :codex_quota_holds
  end
end
