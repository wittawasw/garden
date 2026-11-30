require "active_record"
require "dotenv/load"
require "erb"
require "yaml"

environment = ENV.fetch("APP_ENV", "development")
database_yml = ERB.new(File.read(File.join(__dir__, "migrate/config/database.yml"))).result
config = YAML.safe_load(database_yml, aliases: true).fetch(environment)
data_dir = ENV["GARDEN_DATA_DIR"]
data_dir = ".garden" if data_dir.nil? || data_dir.empty?
config["database"] = File.expand_path("garden.db", data_dir)
config["migrations_paths"] = [File.join(__dir__, "migrate/db/migrate")]
ActiveRecord::Base.configurations = { environment => config }
pool = ActiveRecord::Base.establish_connection(config)

namespace :db do
  task :create do
    pool.with_connection(&:connect!)
  end

  task setup: :migrate

  task migrate: :create do
    pool.migration_context.migrate
  end

  task :rollback do
    pool.migration_context.rollback
  end

  task :status do
    pool.migration_context.migrations_status.each { |row| puts row.join("  ") }
  end
end
