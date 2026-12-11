class BackfillIntentPrOutcomes < ActiveRecord::Migration[8.0]
  def up
    execute <<~SQL
      UPDATE intents
      SET status = CASE pr.state WHEN 'Merged' THEN 'done' ELSE 'review-blocked' END,
          reason = 'PR #' || pr.number || ' · ' || pr.state
      FROM github_pull_requests pr
      WHERE intents.status = 'complete'
        AND pr.state IN ('Merged', 'Closed without merge')
        AND pr.attempt_id = (SELECT MAX(id) FROM attempts WHERE intent_id = intents.id)
    SQL
  end

  def down
    raise ActiveRecord::IrreversibleMigration
  end
end
