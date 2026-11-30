class AddSkillsAndProjectVariables < ActiveRecord::Migration[8.0]
  def up
    add_column :ai_agents, :managed_skills, :text, null: false, default: ""
    create_table :project_variables do |t|
      t.references :project, null: false, foreign_key: true
      t.string :name, :scope, :secret_file, null: false
    end
    add_index :project_variables, [:project_id, :name], unique: true
    select_all("SELECT id, agent_env FROM projects").each do |project|
      project["agent_env"].split.each do |name|
        execute "INSERT INTO project_variables(project_id,name,scope,secret_file) VALUES(#{project['id'].to_i},#{connection.quote(name)},'opencode','')"
      end
    end
    execute "UPDATE projects SET agent_env=''"
  end
end
