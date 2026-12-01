class CreateAssistantChats < ActiveRecord::Migration[8.0]
  def change
    create_table :assistant_chats do |t|
      t.string :title, null: false
    end

    create_table :assistant_turns do |t|
      t.references :assistant_chat, null: false, foreign_key: true
      t.text :question, null: false
      t.text :answer, null: false, default: ""
      t.text :failure, null: false, default: "Reply interrupted."
      t.string :draft_title, null: false, default: ""
      t.string :draft_url, null: false, default: ""
    end
  end
end
