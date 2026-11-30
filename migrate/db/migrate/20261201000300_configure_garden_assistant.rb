class ConfigureGardenAssistant < ActiveRecord::Migration[8.0]
  def up
    change_column_null :assistant_settings, :provider_agent_id, true
    add_reference :assistant_settings, :ai_provider, foreign_key: true
    add_column :assistant_settings, :model, :string, null: false, default: ""
    add_column :assistant_settings, :system_prompt, :text, null: false, default: ""
    add_column :assistant_settings, :enabled, :boolean, null: false, default: false
    execute <<~SQL
      UPDATE assistant_settings SET enabled=1,
        (ai_provider_id,model,system_prompt)=(SELECT ai_provider_id,model,instructions
          FROM provider_agents WHERE id=assistant_settings.provider_agent_id)
    SQL
  end
end
