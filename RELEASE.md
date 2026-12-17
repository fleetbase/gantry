> v1.4.0 ~ "Extensions installed on a server survive upgrades, backups and rollbacks"

## Changes

Fleetbase v0.9.10 keeps extensions installed from the console in `data/extensions` on the server. This engine looks after that folder.

- **Upgrades re-check the installed extensions.** After the new version starts and before the database migrations, the engine runs `php artisan extensions:sync` in the API, then fetches the installed extensions' console files for the versions it resolved. Their migrations then run with core's.
- **An extension that doesn't accept the new version stops the upgrade.** It fails with the new code `extensions_failed`, saying to update or uninstall that extension first, and the install goes back to the previous version. The database is untouched, because the check runs before the migrations.
- **Going back restores the previous extensions.** The upgrade's backup step copies `data/extensions` and the extensions' console files aside. Both an automatic rollback and a later manual one put that copy back before starting the previous version.
- **Backups keep the extensions list.** `data/extensions/composer.json` and `composer.lock` are in every backup. A restore, on the same server or a new one, puts them back and installs exactly those extensions (`extensions:sync --force`). `vendor/` isn't backed up: the lock installs it again.
- New installs create `data/extensions`. An install whose stack has no extensions folder (Fleetbase before v0.9.10) upgrades, backs up and restores as before.

## Upgrading

- Nothing to do. Run `gantry self-update`, or let Gantry update the engine.
