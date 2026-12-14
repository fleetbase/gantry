> v1.3.0 ~ "Valhalla and VROOM routing by default, with a free hosted routing key for every install"

## Changes

- **No more public OSRM.** The engine no longer points Fleetbase at the public OSRM demo server. Fleetbase routes with Valhalla and optimizes with VROOM, and treats that server as not configured anyway.
- **A free routing key for every install.** Right after the first account is created, the install registers for Fleetbase Hosted Routing (`php artisan routing:register`) with that account's email and the install's address, the same as ticking it during Fleetbase's own onboarding. If it can't register, the install still finishes, and the reason is in the install log; an admin can register later in Admin → Fleet-Ops → Routing.
- **Your own routing servers.** `maps.service: own` with `maps.valhalla` and `maps.vroom` points Fleetbase at your own Valhalla and VROOM servers. Their keys, if any, are sealed as `valhalla_key` and `vroom_key`.
- **The Google Maps key is passed whenever there is one**, whichever map is shown, since Google does address search and reverse geocoding.

Configs from earlier versions keep working: `maps.mode: own` with a `maps.routing` address still sets OSRM.
