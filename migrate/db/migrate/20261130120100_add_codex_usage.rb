class AddCodexUsage < ActiveRecord::Migration[8.0]
  def change
    add_column :attempts, :codex_input_tokens, :integer, limit: 8
    add_column :attempts, :codex_output_tokens, :integer, limit: 8

    create_table :codex_quota_holds, id: false do |t|
      t.string :runtime, primary_key: true, null: false
      t.integer :retry_at, null: false
      t.text :model, null: false
    end
  end
end
