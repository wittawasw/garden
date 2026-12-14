# Associate Codex quota and reset requests with individual runtime instances.
# Assign existing accounts to the host's default Codex instance, creating it if needed.
class ScopeCodexAccountsToRuntimes < ActiveRecord::Migration[8.0]
  def up
    execute <<~SQL
      INSERT INTO host_runtimes (host_id, kind, name, version)
      SELECT host_id, 'codex', 'codex', '' FROM host_codex_accounts
      WHERE NOT EXISTS (
        SELECT 1 FROM host_runtimes
        WHERE host_id = host_codex_accounts.host_id AND name = 'codex'
      )
    SQL

    create_table :runtime_accounts, id: false do |t|
      t.references :runtime, primary_key: true, null: false, index: false,
                   foreign_key: { to_table: :host_runtimes }
      t.text :quota, :credit_id, :request_key, :outcome, null: false, default: ""
    end

    execute <<~SQL
      INSERT INTO runtime_accounts (runtime_id, quota, credit_id, request_key, outcome)
      SELECT r.id, a.quota, a.credit_id, a.request_key, a.outcome
      FROM host_codex_accounts a JOIN host_runtimes r ON r.host_id = a.host_id
      WHERE r.name = 'codex'
    SQL
    drop_table :host_codex_accounts
    rename_table :runtime_accounts, :host_codex_accounts
  end

  def down
    create_table :host_accounts, id: false do |t|
      t.references :host, primary_key: true, null: false, index: false, foreign_key: true
      t.text :quota, :credit_id, :request_key, :outcome, null: false, default: ""
    end

    execute <<~SQL
      INSERT INTO host_accounts (host_id, quota, credit_id, request_key, outcome)
      SELECT r.host_id, a.quota, a.credit_id, a.request_key, a.outcome
      FROM host_codex_accounts a JOIN host_runtimes r ON r.id = a.runtime_id
      WHERE r.name = 'codex'
    SQL
    drop_table :host_codex_accounts
    rename_table :host_accounts, :host_codex_accounts
  end
end
