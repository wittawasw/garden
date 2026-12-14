require "securerandom"

class UseUuidv7ForRuntimes < ActiveRecord::Migration[8.0]
  def up
    return if column_exists?(:runtimes, :legacy_id)

    create_table :runtimes_with_uuid, id: false do |t|
      t.text :id, primary_key: true, null: false
      t.integer :legacy_id, limit: 8
      t.text :name, :executable, null: false
    end

    select_all("SELECT id, name, executable FROM runtimes").each do |runtime|
      values = [SecureRandom.uuid_v7, runtime["id"], runtime["name"], runtime["executable"]]
      execute "INSERT INTO runtimes_with_uuid(id, legacy_id, name, executable) VALUES (#{values.map { |value| connection.quote(value) }.join(", ")})"
    end

    drop_table :runtimes
    rename_table :runtimes_with_uuid, :runtimes
    add_index :runtimes, :legacy_id, unique: true
  end

  def down
    raise ActiveRecord::IrreversibleMigration, "New runtimes have no integer ID to restore"
  end
end
