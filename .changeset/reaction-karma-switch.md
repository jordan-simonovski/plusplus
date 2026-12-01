---
"plusplus": minor
---

Reaction karma can now be turned off where it gets noisy. Run `/plusplus-settings reactions off` in a channel, or use the new control on the settings panel, and reactions there stop giving or taking karma and the bot stops replying to them. Workspace admins can turn it off everywhere with `/plusplus-settings reactions workspace off`, and a channel can still turn it back on for itself. Typed karma (`@plusplus @sam ++`) works either way, and removing a reaction you added earlier still takes its karma back.

Self-hosters: reaction karma stays on unless someone turns it off, and the upgrade needs no new scope, event, environment variable or permission.
