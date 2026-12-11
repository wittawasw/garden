class AddGithubPublishing < ActiveRecord::Migration[8.0]
  def change
    add_column :projects, :github_repo, :text, null: false, default: ""
    add_column :projects, :target_branch, :text, null: false, default: ""

    create_table :host_git_tasks do |t|
      t.references :host, :project, null: false, foreign_key: true
      t.references :attempt, foreign_key: true, index: { unique: true }
      t.text :operation, :repo, :target, :state, null: false
      t.text :branch, :sha, :detail, :public_key, null: false, default: ""
    end
    add_index :host_git_tasks, [:host_id, :state]
  end
end
