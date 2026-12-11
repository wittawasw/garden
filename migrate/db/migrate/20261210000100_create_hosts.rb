class CreateHosts < ActiveRecord::Migration[8.0]
  def change
    create_table :host_pairings, id: false do |t|
      t.string :digest, primary_key: true
      t.integer :expires, null: false
    end
    create_table :hosts do |t|
      t.string :name, :platform, :identity, null: false
      t.integer :last_seen, null: false, default: 0
      t.boolean :revoked, :login_requested, default: false, null: false
      t.string :login_status, :login_url, :login_code, default: "", null: false
    end
    add_index :hosts, :identity, unique: true
    create_table :host_runtimes do |t|
      t.references :host, null: false, foreign_key: true
      t.string :kind, :version, null: false
      t.boolean :ready, :enabled, null: false, default: false
    end
    add_index :host_runtimes, [:host_id, :kind], unique: true
    create_table :host_projects do |t|
      t.references :host, :project, null: false, foreign_key: true
      t.text :repository, null: false
    end
    add_index :host_projects, [:host_id, :project_id], unique: true
    add_reference :attempts, :host, foreign_key: true
  end
end
