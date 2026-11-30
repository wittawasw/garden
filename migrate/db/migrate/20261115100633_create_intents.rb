class CreateIntents < ActiveRecord::Migration[8.0]
  def up
    return if table_exists?(:intents)

    create_table :intents do |t|
      t.references :project, null: false, foreign_key: true, index: false
      t.text :title, :goal, :check_cmd, :agent, null: false
      t.text :status, null: false, default: "draft"
      t.text :checkpoint, :reason, :image, :base, null: false, default: ""
      t.integer :attempts, :due, null: false, default: 0
      t.integer :budget, null: false
    end
    add_index :intents, [:status, :due, :id], name: :intent_queue
  end

  def down
    drop_table :intents
  end
end
