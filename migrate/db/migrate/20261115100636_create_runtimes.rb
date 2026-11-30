class CreateRuntimes < ActiveRecord::Migration[8.0]
  def change
    create_table :runtimes do |t|
      t.text :name, null: false
      t.text :executable, null: false
    end
  end
end
