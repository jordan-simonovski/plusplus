---
"plusplus": minor
---

React to a message that mentions people and they get the karma instead of its author, so a 🔥 on "thanks @sam for the fix" goes to Sam. It works on any message, with no `@plusplus` or `++` needed. A message that mentions nobody still credits its author, reactions that take karma away still land on the author, and removing your reaction takes the karma back from whoever got it.

To find the mentions, PlusPlus now reads the one message a karma reaction is added to. The text is checked in memory and never stored or logged. Turn this off for a channel with `/plusplus-settings mentions off` or on the settings panel, and workspace admins can turn it off everywhere with `/plusplus-settings mentions workspace off`.

Self-hosters: this is on by default once you upgrade and needs no new scope, event, environment variable or permission. See "Upgrading to mention karma" in `docs/self-hosting.md` to keep reactions going to the author.
