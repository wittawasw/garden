class CreateAttempts < ActiveRecord::Migration[8.0]
  def up
    return if table_exists?(:attempts)

    create_table :attempts do |t|
      t.references :intent, null: false, foreign_key: true, index: false
      t.text :status, null: false, default: "running"
      t.integer :started, null: false
      t.integer :finished, :pgid, null: false, default: 0
      t.text :session, :head, :tree, :diff, :summary, null: false, default: ""
    end
    add_index :attempts, "(1)", unique: true, where: "status = 'running'", name: :one_running
    add_index :attempts, [:intent_id, :id], name: :attempt_history
  end

  def down
    drop_table :attempts
  end
end
