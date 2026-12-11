class AddHostProjectSetup < ActiveRecord::Migration[8.0]
  def change
    add_column :host_projects, :setup_command, :text, null: false, default: ""
  end
end
