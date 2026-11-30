class CreateSessions < ActiveRecord::Migration[8.0]
  def up
    return if table_exists?(:sessions)

    create_table :sessions, id: :text, primary_key: :token do |t|
      t.integer :expires, null: false
    end
  end

  def down
    drop_table :sessions
  end
end
