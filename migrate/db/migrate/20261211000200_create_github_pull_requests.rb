class CreateGithubPullRequests < ActiveRecord::Migration[8.0]
  def change
    create_table :github_pull_requests do |t|
      t.references :attempt, null: false, foreign_key: true, index: { unique: true }
      t.text :repository, :state, null: false
      t.integer :number, :updated_at_github, null: false
      t.text :merge_sha, null: false, default: ""
      t.integer :merged_at, null: false, default: 0
    end
    add_index :github_pull_requests, [:repository, :number], unique: true
  end
end
