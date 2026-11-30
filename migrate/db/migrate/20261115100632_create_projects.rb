class CreateProjects < ActiveRecord::Migration[8.0]
  def up
    return if table_exists?(:projects)

    create_table :projects do |t|
      t.text :name, null: false
      t.text :path, null: false
    end
    add_index :projects, :path, unique: true
  end

  def down
    drop_table :projects
  end
end
