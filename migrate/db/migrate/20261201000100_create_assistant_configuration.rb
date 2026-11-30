class CreateAssistantConfiguration < ActiveRecord::Migration[8.0]
  def change
    create_table :ai_providers do |t|
      t.string :name, null: false, index: { unique: true }
      t.string :endpoint, :key_file, null: false
    end
    create_table :provider_agents do |t|
      t.references :ai_provider, null: false, foreign_key: true
      t.string :name, null: false, index: { unique: true }
      t.string :model, null: false
      t.text :instructions, null: false
    end
    create_table :assistant_settings do |t|
      t.references :provider_agent, null: false, foreign_key: true
    end
  end
end
