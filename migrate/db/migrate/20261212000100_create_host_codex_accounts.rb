class CreateHostCodexAccounts < ActiveRecord::Migration[8.0]
  def change
    create_table :host_codex_accounts, id: false do |t|
      t.references :host, null: false, foreign_key: true, primary_key: true, index: false
      t.text :quota, null: false, default: ""
      t.text :credit_id, null: false, default: ""
      t.text :request_key, null: false, default: ""
      t.text :outcome, null: false, default: ""
    end
  end
end
