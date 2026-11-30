class AddAiAgents < ActiveRecord::Migration[8.0]
  def change
    create_table :ai_runtimes, id: false do |t|
      t.string :kind, primary_key: true, null: false
      t.text :binary, :auth_mode, :config, null: false
    end

    create_table :ai_agents do |t|
      t.text :runtime, :name, :model, :prompt, :skills, null: false
      t.boolean :archived, null: false, default: false
    end
    add_foreign_key :ai_agents, :ai_runtimes, column: :runtime, primary_key: :kind
    add_index :ai_agents, :runtime

    add_column :intents, :agent_profile, :text, null: false, default: ""
    add_column :projects, :agent_env, :text, null: false, default: ""
  end
end
