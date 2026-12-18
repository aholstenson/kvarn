# Changelog

## [0.10.0](https://github.com/aholstenson/kvarn/compare/v0.9.0...v0.10.0) (2026-12-18)


### Features

* Add --pr-text to chat submit and /submit ([a3f7bb6](https://github.com/aholstenson/kvarn/commit/a3f7bb6d6b678a4fa9d69dae6b90496604864c5c))
* Add a timeline that measures sandbox boot phases ([02cbbe6](https://github.com/aholstenson/kvarn/commit/02cbbe661e107eea13b9cfb997903fadddd3b3e1))
* Add an API to raise the budget of a chat session ([977d851](https://github.com/aholstenson/kvarn/commit/977d8514a949abc501b71b46ff4c2f7ca0bd26f7))
* Add an interactive mode that asks the user when unsure ([83751f4](https://github.com/aholstenson/kvarn/commit/83751f4a28002be0a6193682dfd2ca886d3b8a7a))
* Add fsck and policy checks for guest commit bundles ([cff138e](https://github.com/aholstenson/kvarn/commit/cff138e0ec098245a9be62b7d7acc221072dfca8))
* Add the interactive session API and its events ([4741cce](https://github.com/aholstenson/kvarn/commit/4741cce883bb4cf3233eb64fc1c29df665d64117))
* **agent:** Let batch agents commit and merge with git ([692f3c5](https://github.com/aholstenson/kvarn/commit/692f3c541b1136f341c49896c9b4fd39a397727c))
* **agent:** Let chat agents commit their work with git ([307e742](https://github.com/aholstenson/kvarn/commit/307e7424d34ced082684b4ade1eed32dedacfdcd))
* **agent:** Let edit_file and write_file write to the scratch dir ([e856260](https://github.com/aholstenson/kvarn/commit/e8562603cd5f128331b0fb3f589adb338a320b76))
* **agent:** Let the agent add a whole task plan in one call ([1ab2e41](https://github.com/aholstenson/kvarn/commit/1ab2e41e5bc952d6390ce50669ab73300d7bd03c))
* **agent:** Stop naming merge tools in agent prompts ([6b2d6d8](https://github.com/aholstenson/kvarn/commit/6b2d6d8f48d45e9b573da0b3a55be4a70892220c))
* **agent:** Tell chat agents how to deepen a shallow clone to merge ([94ea811](https://github.com/aholstenson/kvarn/commit/94ea81179ecf3d7c41c140cf04789d723b223087))
* Ask the agent to finish an unfinished merge before delivery ([c413d4f](https://github.com/aholstenson/kvarn/commit/c413d4fc4f3de45e790f3ccbf33222af3ac92663))
* Bring a chat's preview back after resume and on visit ([d9d99f2](https://github.com/aholstenson/kvarn/commit/d9d99f20a3f49861edce3fdae7b92ca06fa34704))
* Bundle a host commit for a guest that lacks it ([006eee5](https://github.com/aholstenson/kvarn/commit/006eee50c5293c8fbc01ab8cccf5493580d88cce))
* Cap the spend of one chat turn and allow raising a cap ([a27e64d](https://github.com/aholstenson/kvarn/commit/a27e64d0f605a835769e4bf074fba4a57d79b3dc))
* Chat with an interactive session from the CLI ([f9f4804](https://github.com/aholstenson/kvarn/commit/f9f480425db0a494250e1345bfdefb45bc0ea1a3))
* Configure idle suspend and snapshot limits for chats ([c31211e](https://github.com/aholstenson/kvarn/commit/c31211efee16aa513a05cd1a4849240ccc91f2ff))
* Delete a forge branch only while it holds a known commit ([f79acc3](https://github.com/aholstenson/kvarn/commit/f79acc3d7956330b6c4f206403345d6f2e2d1b00))
* Delete abandoned delivery branches from the forge ([5e404ed](https://github.com/aholstenson/kvarn/commit/5e404ed0fe4eb3977579d215c390e49094e35558))
* Deliver a batch agent's own commits as they are ([15e5f9a](https://github.com/aholstenson/kvarn/commit/15e5f9adf91367c974f29161955600c3931ec271))
* Deliver a chat agent's own commits as they are ([7e7221a](https://github.com/aholstenson/kvarn/commit/7e7221a3b68439b25b8438235d0cdde46dba409d))
* Follow a chat's diff and read its files in the CLI ([58db0b9](https://github.com/aholstenson/kvarn/commit/58db0b9f32144bfd86eeff09e2dddce42f770e01))
* Give interactive sessions their own budget config ([f7a9860](https://github.com/aholstenson/kvarn/commit/f7a9860832af89f594c7db6bbc90a4d02b505b26))
* Keep a sandbox usable across a VM suspend and resume ([61a74a5](https://github.com/aholstenson/kvarn/commit/61a74a5d725351291981025ce8ca27c2f9c3b3bf))
* Keep interactive sessions, transcripts and messages ([cfaa996](https://github.com/aholstenson/kvarn/commit/cfaa996eb48cceb8bb9628061256afb9b506559d))
* Let a chat serve a preview of its work ([551e3a9](https://github.com/aholstenson/kvarn/commit/551e3a98319ca9d8f8c05fdcff538283ec7f6acc))
* Let a chat submit revise a person's pull request text ([a464e22](https://github.com/aholstenson/kvarn/commit/a464e2267c18a578d090cbee0f09c98cb0623121))
* Let a cost budget include spend from earlier turns ([7488d37](https://github.com/aholstenson/kvarn/commit/7488d37c06905b65ea5a9b1af07f6c2d0d47efb8))
* Let a runner register again with its reconnect secret ([73d2e82](https://github.com/aholstenson/kvarn/commit/73d2e825a02eea64c1a1d4b7a92dc9be3d86e033))
* Let chat agents fetch the newest branches as origin ([70963af](https://github.com/aholstenson/kvarn/commit/70963afa3497fee408a076af687f39c0e356597c))
* Let clients read files from a chat's scratch dir ([57198b0](https://github.com/aholstenson/kvarn/commit/57198b006d2a8ef7e3a9417a8969e34c488d9365))
* Let kvarn.yml name preview hosts for chats ([bc58b33](https://github.com/aholstenson/kvarn/commit/bc58b3323c4d623ed51b5e51dc9b912ceb84b360))
* Let later messages ship files and record turn commits ([52bfe16](https://github.com/aholstenson/kvarn/commit/52bfe1630dc1eb64bbc6ca75d4ccb1dc5b128e8a))
* Let operators set how long abandoned branches stay ([cc7d450](https://github.com/aholstenson/kvarn/commit/cc7d450bb7f7521cdf4548822d93b3f65aff4226))
* Let the agent check and restart its chat preview ([5af1037](https://github.com/aholstenson/kvarn/commit/5af1037ec20ad94e39396048e45f31459cd70c1f))
* Let the agent hold a multi-turn chat that survives restarts ([547b504](https://github.com/aholstenson/kvarn/commit/547b504f857d0a799fc248a6dbef4eed4189af5f))
* Let the chat agent run on its own model slot ([04d69fa](https://github.com/aholstenson/kvarn/commit/04d69fac9f7f85cab540c015dae9a8318222506e))
* Let the egress proxy CA be saved and loaded again ([f969e15](https://github.com/aholstenson/kvarn/commit/f969e158e8ec8bc96e3db25e5dfdadcec6c2a4c1))
* Let users check and restart a chat's preview ([a973512](https://github.com/aholstenson/kvarn/commit/a97351221378facf2758e357bc922b6ddcd7e8b1))
* Let VM providers offer pause and suspend ([05827d3](https://github.com/aholstenson/kvarn/commit/05827d3d7389ab8a151dc68d4483ae7d171f06a9))
* Measure each boot phase inside the sandbox ([d745775](https://github.com/aholstenson/kvarn/commit/d745775108d6cdca26fe298c6fc6f17f6fa8b43e))
* Move and copy VM disks without filling their holes ([3159e0b](https://github.com/aholstenson/kvarn/commit/3159e0bb1de9d39669067d2f8565d430a0f9a7f4))
* Move guest commits to and from the host as git bundles ([952ba2c](https://github.com/aholstenson/kvarn/commit/952ba2caea1db0852fe4e52e8b9804ae223fb776))
* Raise a chat budget with kvarn chat budget and /budget ([6b339c5](https://github.com/aholstenson/kvarn/commit/6b339c5c83fc75b838a5c6b967162998aabb3190))
* Raise the budget of a chat session over the API ([09f03eb](https://github.com/aholstenson/kvarn/commit/09f03eb19871465eda4084ab9217aa3bd9fbb284))
* Read guest git trust options from orchestrator.toml ([0b0d9e4](https://github.com/aholstenson/kvarn/commit/0b0d9e48e076c685793b75221b3b13c101b4ca9b))
* Read per-project guest git trust options from projects.toml ([adb905f](https://github.com/aholstenson/kvarn/commit/adb905f9f3da92558a46f285dbb90ffedcd1fa9f))
* Record raised chat budgets and budget events ([a956083](https://github.com/aholstenson/kvarn/commit/a956083e82bbe5063ee9995189a119c998320c20))
* Record VM work as plain commits in a host clone ([12a248d](https://github.com/aholstenson/kvarn/commit/12a248d3414d1e288e5fef2524087c03a474d73c))
* Refuse resolve-conflicts in kvarn local job ([04ff367](https://github.com/aholstenson/kvarn/commit/04ff36785faa41d246a2a777f893fa278fb83203))
* Refuse to deliver an unfinished merge from a job ([42b2cfb](https://github.com/aholstenson/kvarn/commit/42b2cfba0c10e42a73da0c458d7800bc232dcd6e))
* Remember branches a failed delivery left on the forge ([b53d73c](https://github.com/aholstenson/kvarn/commit/b53d73c33dd3006d7f297ee977c4703b54fe9537))
* Renew the proxy CA of long-lived chat VMs ([dcafdd9](https://github.com/aholstenson/kvarn/commit/dcafdd9fc8578c4e0db8d00b8daf45f826a9f1e0))
* Report an unfinished merge, rebase or cherry-pick at each sync ([b856afd](https://github.com/aholstenson/kvarn/commit/b856afdeb9db13212ae403c1b1b87005235df31d))
* Report each chat submit outcome as a typed event ([d044f1b](https://github.com/aholstenson/kvarn/commit/d044f1b5db6e3574cf4aeee7561a4d59ec3c411c))
* Report how long each sandbox boot phase takes ([53b9225](https://github.com/aholstenson/kvarn/commit/53b92257d1ce2f5b1e7ffbeb68dc228c26f4071a))
* Resolve guest git trust options per project, then per host ([205486d](https://github.com/aholstenson/kvarn/commit/205486d7378b6de07cea0f54c416c53b483714ab))
* Run interactive chat sessions with turns and submits ([ab2de47](https://github.com/aholstenson/kvarn/commit/ab2de473c9b6c55630355596014c271c3a513d02))
* **runner:** Reconnect to the host when the bridge breaks ([86fccf7](https://github.com/aholstenson/kvarn/commit/86fccf71ce6bb7144edebe90d962f59455d80844))
* Send boot timing to session watchers ([c4a9bf8](https://github.com/aholstenson/kvarn/commit/c4a9bf80cdcf13160eac0a35b62021c30499e438))
* Send multi-line messages and files in kvarn chat ([176bca3](https://github.com/aholstenson/kvarn/commit/176bca3565fdf3674b1d2de8585268a6971ee0ac))
* Serve a per-VM git endpoint on the gateway ([3de47c8](https://github.com/aholstenson/kvarn/commit/3de47c82975e95096349786087c7d0ead0467d0e))
* Serve a read-only git remote that refreshes from the forge ([8c61fd4](https://github.com/aholstenson/kvarn/commit/8c61fd41565e31e87c1842e7c4adf4555d0319c5))
* Show a chat's changes live while the agent works ([01b02ab](https://github.com/aholstenson/kvarn/commit/01b02ab5f4f9c4ff351dda0abc163d804a3639c4))
* Show a chat's diff from its merge base with the base branch ([1216c5f](https://github.com/aholstenson/kvarn/commit/1216c5f043ae718ccd2481c5752f1e5e308780e4))
* Show cache skips and kvarn.yml warnings in sessions ([50ea576](https://github.com/aholstenson/kvarn/commit/50ea5766af0ff40ddcbfe05f08be529ec8f3afe5))
* Show how long a sandbox boot took in session events ([5d96af5](https://github.com/aholstenson/kvarn/commit/5d96af50c449364e34fa7368fb3c3890cfe87931))
* Show interactive session events when watching ([66f0614](https://github.com/aholstenson/kvarn/commit/66f0614f2a0a94402c034b3234d1124fec43cd5b))
* Show the live diff in the chat view ([a6d9017](https://github.com/aholstenson/kvarn/commit/a6d90177d54b5c6fa671f0d82bbb66cdf7329455))
* Stop chat turns at the turn cap and the session total ([e1e39ad](https://github.com/aholstenson/kvarn/commit/e1e39ad43069f676740fb778258812d513a455b7))
* Store chat preview decisions and records ([8823ec8](https://github.com/aholstenson/kvarn/commit/8823ec85e4d9c01b0eb3269b0d871d39f1456a0e))
* Suspend and resume interactive sessions ([9416fe9](https://github.com/aholstenson/kvarn/commit/9416fe94ba0422fc86ca41b39c866452acbb122a))
* Suspend Linux VMs to disk and resume them ([54feb19](https://github.com/aholstenson/kvarn/commit/54feb199899937a2dadbe35a84c27dfb2476920f))
* Suspend macOS VMs to disk and resume them ([3167cc8](https://github.com/aholstenson/kvarn/commit/3167cc875c5ae2102fbd0184a0d12fb71e5d972a))


### Bug Fixes

* Accept only the export refs in a chat's guest bundle ([e407b15](https://github.com/aholstenson/kvarn/commit/e407b158ee202c390b9e069c44bc85209083c775))
* **agent:** Accept "done" and similar words as task statuses ([f5e0e41](https://github.com/aholstenson/kvarn/commit/f5e0e41ed520e7dc4608ccb9f989a616cfe5fea1))
* **agent:** Explain refused paths and where to read scratch files ([0309fa8](https://github.com/aholstenson/kvarn/commit/0309fa8864c766a5b2b886bdd9e7c2b573262ef6))
* **agent:** Let read_file read ../scratch and ../attachments ([9e1f521](https://github.com/aholstenson/kvarn/commit/9e1f521a7b1c3c52dc29baecad23267266b5e8b3))
* **agent:** Show the current file when an edit has stale anchors ([3398ece](https://github.com/aholstenson/kvarn/commit/3398eceebeff2b6af8492740be8a3b3fee6e8d8b))
* Answer chat messages that waited when the host stopped ([9d2b79c](https://github.com/aholstenson/kvarn/commit/9d2b79c2ac539379a63f6dc696bc5693286974c1))
* Apply operator preview limits to the preview VM ([3b56db7](https://github.com/aholstenson/kvarn/commit/3b56db7b91547c128c023ba5c4ce09cf662c6a66))
* Boot a repository without kvarn.yml again ([9c321f9](https://github.com/aholstenson/kvarn/commit/9c321f900d7c3123727d403bf2846e5644eb31ad))
* Bound slow guest fetches and bundle checks on the host ([c43a079](https://github.com/aholstenson/kvarn/commit/c43a079cd67c7589ead619fcd00ee22341a9edb5))
* Capture a file changed in the same second as the index ([c4d4cec](https://github.com/aholstenson/kvarn/commit/c4d4ceca0274b0b9c33783ed73ad2e91c5780671))
* Check chat attachments against the chat's own model ([7f858f8](https://github.com/aholstenson/kvarn/commit/7f858f888379b5be9ba1cd1be5af90eedaacfde1))
* Close the old preview shell when a chat resumes ([2e09575](https://github.com/aholstenson/kvarn/commit/2e0957553d19b3e1df70ddc835e0b89e97af4c34))
* Deliver nothing when the agent's commits cancel out ([7bfc061](https://github.com/aholstenson/kvarn/commit/7bfc0615f9dd6df59933a135ae24f64dcc066200))
* Deliver the chat workspace that passed validation ([e282d37](https://github.com/aholstenson/kvarn/commit/e282d37c101021daacf3985d9df4b071c2c01bf4))
* Extract batch job changes from staged blobs, not worktree paths ([a241f4b](https://github.com/aholstenson/kvarn/commit/a241f4b09be29792e960dd32e4b198776fdde437))
* Fail a chat restore cleanly without a project store ([03b1177](https://github.com/aholstenson/kvarn/commit/03b11779ce8aaaab7300161f85809f65733a5712))
* Finish a chat delivery when the chat is cancelled ([9363132](https://github.com/aholstenson/kvarn/commit/936313220337ab3cf54e6297beb3d59091ecdfe2))
* Give a chat guest a delivered commit it never got ([d03bc68](https://github.com/aholstenson/kvarn/commit/d03bc68f23dd70c64e4743c452a70d585a57a3c5))
* Guard preview state transfers against the agent user ([363d3db](https://github.com/aholstenson/kvarn/commit/363d3dba14d6fb41ebd567da53af3f7bc667ffa9))
* Include files hidden by index bits in chat snapshots ([d373f74](https://github.com/aholstenson/kvarn/commit/d373f743ffbfa8d317c8fc58c4cd4a863de344d0))
* Keep /detach as leave and clear chat files with /unattach ([9a1d43a](https://github.com/aholstenson/kvarn/commit/9a1d43a5715999a0a04407bf34c000868271a113))
* Keep a chat's stored commits referenced until replaced ([f535beb](https://github.com/aholstenson/kvarn/commit/f535bebea3981381e25d205459379d7eaf362cc5))
* Keep a failed chat git refresh for the refresh interval ([3002ade](https://github.com/aholstenson/kvarn/commit/3002ade00482b71f417423ba86dc7ea326549087))
* Keep a person's title after --pr-text revised only the description ([5757450](https://github.com/aholstenson/kvarn/commit/575745060d0ea875089d96ab318013b3123604a8))
* Keep cache restore from following agent symlinks as root ([9152411](https://github.com/aholstenson/kvarn/commit/91524111a0228e1d0ff1175700a6a9246d3f4a43))
* Keep cache restore from giving existing directories to the agent ([6783d1d](https://github.com/aholstenson/kvarn/commit/6783d1d9d26ad12c45f754cfc8d0f6f7384d5f4e))
* Keep chat deliveries and chats intact across a restart ([1ed324c](https://github.com/aholstenson/kvarn/commit/1ed324ce22f34b9fa3d6dc7f36c5fd629d877178))
* Keep guest files out of host checkouts on a chat resume ([00cb1c4](https://github.com/aholstenson/kvarn/commit/00cb1c4b940923014982ce2c1660f7c49593ac2c))
* Keep preview server workers alive through prompt checks ([ad150dd](https://github.com/aholstenson/kvarn/commit/ad150dd3cf0fb62d0bbaa6ffdbd07ffd8bd8ddb9))
* Keep pull request text after a job that only merges ([4dfa852](https://github.com/aholstenson/kvarn/commit/4dfa852689c230fdcec5ad743719ab21911952ef))
* Keep suspended chats asleep while the host drains ([371c576](https://github.com/aholstenson/kvarn/commit/371c57615aa9f52ad81bad1f126e619f8e6c13ce))
* Let a chat submit again after a delivery failed midway ([fb54406](https://github.com/aholstenson/kvarn/commit/fb54406b3c6e365d6d63910386ddea804e960943))
* Let a chat submit again to its pull request ([58d02ce](https://github.com/aholstenson/kvarn/commit/58d02ce6ade4859d1f741a503583d6f2988e161a))
* Let a chat submit its work after the budget is spent ([6e9f583](https://github.com/aholstenson/kvarn/commit/6e9f5839ea439c68b4a084c452c40be8523281c4))
* Limit concurrent guest fetches and stream their requests ([7bb2eb5](https://github.com/aholstenson/kvarn/commit/7bb2eb532958c536704eb2eccde6da7c06110fbf))
* Never follow agent symlinks in preview state as root ([1829124](https://github.com/aholstenson/kvarn/commit/182912422ad2bcd5233e729a148c36fc5f5c82a3))
* Pick VM vsock CIDs and ports at random ([00598d7](https://github.com/aholstenson/kvarn/commit/00598d7c6c052f188f670c6d1eb8f828df35f89c))
* Push exactly the checked tree when a chat submits ([e6ac894](https://github.com/aholstenson/kvarn/commit/e6ac8940e7a2058bd29f9f67bc33ef72fc9e7e47))
* Quote chat messages sent during a delivery in the next submit ([17f6e70](https://github.com/aholstenson/kvarn/commit/17f6e70f15701c1b7fc88cc249eeb38f849bbe61))
* Refuse a chat sync whose guest head is not the chat's ([2bf341d](https://github.com/aholstenson/kvarn/commit/2bf341d643f046a4ea1a97856ae9e32e5377586d))
* Refuse cache and preview state paths outside the guest home ([80e13bc](https://github.com/aholstenson/kvarn/commit/80e13bce04f831b811492f55350762f45245a4d0))
* Refuse forged commit identities and cap checked commits ([0ebd796](https://github.com/aholstenson/kvarn/commit/0ebd7962606fe1fdcad383300dc1c845a63613c5))
* Refuse guest bundles with unexpected refs or huge objects ([cbe496c](https://github.com/aholstenson/kvarn/commit/cbe496c06525473d57e844ba6538017139b37b34))
* Refuse preview state paths outside the guest home ([13c0865](https://github.com/aholstenson/kvarn/commit/13c0865dcd2b1bbaa333f6450e41d3d8bd050150))
* Refuse preview state with set-user-ID root files ([3744e95](https://github.com/aholstenson/kvarn/commit/3744e95c45961258f0a5770c8c8c0d7a6bb92d41))
* Replace proxy leaf certificates before they expire ([befd27e](https://github.com/aholstenson/kvarn/commit/befd27edcf6f69a4fd23a1b5a97f8cba951f3b36))
* Resume a chat cold when its snapshot predates guest commits ([1d889a7](https://github.com/aholstenson/kvarn/commit/1d889a7e04b5b25bd38ddf317b9ceb6328b3dd62))
* Retry the guest's first fetch when the forge fails before boot ([f3fb0f8](https://github.com/aholstenson/kvarn/commit/f3fb0f8c3d52767173faf229cfc9a205230e57b3))
* **runner:** Refuse symlinks and links in streamed guest file paths ([bcd03ea](https://github.com/aholstenson/kvarn/commit/bcd03ea3e894503a4b21891152d797b52e0832e4))
* **runner:** Stop file tools from following symlinks out of the workspace ([3477641](https://github.com/aholstenson/kvarn/commit/3477641dd8dedf140cb21568ff7c8b3ed9957af9))
* Save and restore caches as the kvarn user and report skips ([a2d4de3](https://github.com/aholstenson/kvarn/commit/a2d4de3c6fc5afb8fb887247ce56286366148a9f))
* Say nothing is new when a chat's commits cancel out ([6cfd1ec](https://github.com/aholstenson/kvarn/commit/6cfd1ec7ba26502f5a5b660199f9791a2657feb1))
* Say that --pr-text had no effect on a new pull request ([1abefad](https://github.com/aholstenson/kvarn/commit/1abefad644cca0844bb4c53979cfbc42c98a0d3c))
* Say why a chat submit is refused when one is running ([d3c7d26](https://github.com/aholstenson/kvarn/commit/d3c7d26e62f704792c2d213fa0ae5dac9215e0ef))
* Skip a cache path outside the home dir with a warning ([84eeb86](https://github.com/aholstenson/kvarn/commit/84eeb862f7a9921e5c9226b960438db114936eb5))
* Stage cache tarballs in a root-only guest directory ([f027ce2](https://github.com/aholstenson/kvarn/commit/f027ce252f1d2895dd5a0cbcde6e41bf3d6e6c7d))
* Start no job from the backlog once a drain is set ([7d3f6e8](https://github.com/aholstenson/kvarn/commit/7d3f6e8379d5d16d5f1a898b61caf6965ed6056b))
* Stop a chat closed while the dispatcher claims it ([884009f](https://github.com/aholstenson/kvarn/commit/884009f65f51961899eea92a9d6a84c1102828b5))
* Stop git bundle transfers from following guest symlinks ([86eaa0a](https://github.com/aholstenson/kvarn/commit/86eaa0ab7d8c7d19b89f3e5c27e00ed524296370))
* Stop kvarn local from killing the orchestrator's VMs ([74d0263](https://github.com/aholstenson/kvarn/commit/74d0263a3f28adcffbfb85c0bfb6924e19a3410a))
* Suspend a delivering chat session after a restart ([d0d8cba](https://github.com/aholstenson/kvarn/commit/d0d8cba22c87a976a2d1059ea876f7b8aa1ecf59))
* Tell a chat agent about a new pull request branch after a restart ([3e887a6](https://github.com/aholstenson/kvarn/commit/3e887a68c75e47adbdbe6c12e5606715875b7a16))
* Validate a chat's work again after a history fix turn ([09adbbf](https://github.com/aholstenson/kvarn/commit/09adbbf934991f9eb5f236293964eaba396a460a))


### Performance Improvements

* Clone VM disks with reflinks on Btrfs and XFS ([be72c75](https://github.com/aholstenson/kvarn/commit/be72c75dbece9f01609472a4f9b06cbf33c20190))
* Read only the asked part of a chat diff ([17194e6](https://github.com/aholstenson/kvarn/commit/17194e688891701d41cd88b294b5b3d7fcd7b6bc))

## [0.9.0](https://github.com/aholstenson/kvarn/compare/v0.8.0...v0.9.0) (2026-11-17)


### Features

* Attempt to recover from content filter blocks ([ff1dff5](https://github.com/aholstenson/kvarn/commit/ff1dff538c046f83c35d19de981ed7632ea911ea))
* Enable stall timeout for agents ([958ed40](https://github.com/aholstenson/kvarn/commit/958ed406e8d062e3df09c04a8a7ed2b982cdd8a1))
* Keep PR title and description current after follow-ups ([17f0460](https://github.com/aholstenson/kvarn/commit/17f046066c8fc2f7b255016c1bd70fa89bbf1a43))
* Keep retrying delivery to the forge for up to 6 hours ([8553733](https://github.com/aholstenson/kvarn/commit/85537334b5446d8e5df5b42ad755ff177b88397b))
* Let the agent delegate simple changes to a fast model ([8158283](https://github.com/aholstenson/kvarn/commit/81582838f8d719be25d51c69647196204b3b246f))
* Let the coding agent hand off tasks to a general-purpose sub-agent ([b01283f](https://github.com/aholstenson/kvarn/commit/b01283ff94efca062611a15934d4c08b39f7916c))
* Retry VM boot with a new VM when it fails to start ([3c7d57c](https://github.com/aholstenson/kvarn/commit/3c7d57c46557f68edb9c463231476536a665fd60))
* Set request timeout on LLM calls ([eea81f6](https://github.com/aholstenson/kvarn/commit/eea81f6c30ebc8bacc549fbbd1e0279db0d1e32c))
* Show sub-agent progress and event times in jobs watch ([4ea91fe](https://github.com/aholstenson/kvarn/commit/4ea91feb1d1baa33ff3ae43ce7775446548b9d67))
* Support attachments for jobs ([6018081](https://github.com/aholstenson/kvarn/commit/6018081514feb0bc305ce40549135d88c5d93a69))
* Support validation prompts via kvarn.yml and API ([972855f](https://github.com/aholstenson/kvarn/commit/972855f64f6042fcafd2e9c83804c961938e94d8))
* Update llms-go to 0.12.0 ([912ded6](https://github.com/aholstenson/kvarn/commit/912ded63921a4264074d3bf4f625461415087bb4))
* Write PR descriptions that explain the change ([1c40538](https://github.com/aholstenson/kvarn/commit/1c405383225e4a8b4ddc6a84a76be785161271d8))


### Bug Fixes

* Retry a model step when its stream is cut off mid-reply ([1385ffc](https://github.com/aholstenson/kvarn/commit/1385ffcc3f18116d39b0c285db064b1b6dbd1e78))

## [0.8.0](https://github.com/aholstenson/kvarn/compare/v0.7.0...v0.8.0) (2026-10-13)


### Features

* Ability to link a branch's preview in posted comments ([a6e10d1](https://github.com/aholstenson/kvarn/commit/a6e10d12bc343f27bbce2721ba1a0a13c1056413))
* Add support for hosting previews ([#13](https://github.com/aholstenson/kvarn/issues/13)) ([5c44c67](https://github.com/aholstenson/kvarn/commit/5c44c672502c63cce63fdea9a8d32d9724b6c948))
* Allow preview environments to relax network egress rules ([94363f2](https://github.com/aholstenson/kvarn/commit/94363f287921b4b1e340f587ceaedbe8430476d3))
* Cache Nix downloads ([3129a51](https://github.com/aholstenson/kvarn/commit/3129a51bd77e7adcf47f0aebae4ea7002c4ab130))
* Events for when the LLM is working ([fea8498](https://github.com/aholstenson/kvarn/commit/fea8498f48411c4122587f1f77c8fa6645b8ba40))
* Improve throughput of preview requests ([3967e61](https://github.com/aholstenson/kvarn/commit/3967e6195472f73abd5c7dfce9a6b75808347f85))
* Resolve nixpkgs version in the orchestrator ([e13d406](https://github.com/aholstenson/kvarn/commit/e13d406e6714e9ea2f3edb2be2dd4e6308788ad2))
* State management for previews ([037c10c](https://github.com/aholstenson/kvarn/commit/037c10c210a5ec7cf7522b9cfca840cfb25467f9))
* Stop preview environments a background tab is only polling ([43695a0](https://github.com/aholstenson/kvarn/commit/43695a05684c463ed9a50d91c8e70271b243b984))
* Support for merging in changes into PRs ([fe882ce](https://github.com/aholstenson/kvarn/commit/fe882cee28a418ce5b7453942d011d2dfabc10d1))
* Update to llms-go 0.11.0 ([9dae259](https://github.com/aholstenson/kvarn/commit/9dae25910e5fc8eda1c792854ca564445b62688e))
* Update to llms-go 0.9.0 ([e085731](https://github.com/aholstenson/kvarn/commit/e085731a6e4ad0ce3938d6dd436ee7a1e4d99ff5))
* Upgrade ConnectRPC to v2 ([7cf8eb6](https://github.com/aholstenson/kvarn/commit/7cf8eb67d1348ba0305a84dc1c1846d0bfbc411d))
* Use copy-on-write cloning for the VM on macOS ([a8cd31e](https://github.com/aholstenson/kvarn/commit/a8cd31eed9791e8d98728dfa8988e34e4456d338))


### Bug Fixes

* **image:** Dependency installs survive a slow or stalled download ([6179724](https://github.com/aholstenson/kvarn/commit/6179724f630b33fec13c4ad127a6f3c2b49e11ba))
* Keep a preview alive while a WebSocket or SSE stream is connected ([28ca4d5](https://github.com/aholstenson/kvarn/commit/28ca4d53c399e20e4f1f7c7565f041a075ed5ba5))
* Keep the sandbox alive when a command prints bytes that are not UTF-8 ([716b69e](https://github.com/aholstenson/kvarn/commit/716b69e145f7a09095a205e58cca3ae7ce19cffb))
* Pass validation results properly to the model for processing ([1d0ecf5](https://github.com/aholstenson/kvarn/commit/1d0ecf5d3f7df335300526d246df34f44985a3a4))
* Report a dead sandbox runner at once instead of after a timeout ([4077b1f](https://github.com/aholstenson/kvarn/commit/4077b1ff42fb0d87dbb5f8e704b75c8245e2db19))
* Tool calls no longer expire waiting behind a long-running command ([7d5731a](https://github.com/aholstenson/kvarn/commit/7d5731aae741f924160840af23a750589405e4ba))

## [0.7.0](https://github.com/aholstenson/kvarn/compare/v0.6.0...v0.7.0) (2026-08-18)


### Features

* Bound tool output so one runaway command can't blow the context window ([a79d425](https://github.com/aholstenson/kvarn/commit/a79d425b566e49d1f1776ab65cba922b906265c5))
* Drop result header in review comments ([83a64e5](https://github.com/aholstenson/kvarn/commit/83a64e5b2be5f624b18224f88817dac4c44bea98))
* Give read_file a default window and refuse files too large to anchor ([e5d9e76](https://github.com/aholstenson/kvarn/commit/e5d9e7686d985161f1dc119be39f9c365fe2b912))
* Improve PR title and description to be more resilient to LLM errors ([3a0f434](https://github.com/aholstenson/kvarn/commit/3a0f43488af469142ceaa3a94fff26db4f94cf4f))
* Let operators template a per-comment metadata header onto PR comments ([a920ca4](https://github.com/aholstenson/kvarn/commit/a920ca43cf1d9d31cfaf4b393d6a5c23ff0b30b0))
* Make search_files use ripgrep, add result caps and an overflow summary ([22a620e](https://github.com/aholstenson/kvarn/commit/22a620e03ab3caa76c381c7ffb9a9b8a9a94793b))
* Prune noise from list_files, cap it and show directories ([8216cd0](https://github.com/aholstenson/kvarn/commit/8216cd040e916902c67dacd76fd80a4d571b58f1))


### Bug Fixes

* Make sections in agent summary non-empty to support OpenAI strict mode ([3a647c8](https://github.com/aholstenson/kvarn/commit/3a647c8946736dffac4a9f0361f19ffcfc837132))
* Re-read model config per job so agents.toml edits apply without a restart ([25fe18d](https://github.com/aholstenson/kvarn/commit/25fe18d29562c385111d3b614e3a4213983e6641))
* Truncate over-long PR titles when submitting to Github ([2931829](https://github.com/aholstenson/kvarn/commit/2931829653ac31f8751348d84dfc769aceae7369))

## [0.6.0](https://github.com/aholstenson/kvarn/compare/v0.5.0...v0.6.0) (2026-08-11)


### Features

* Add a version command reporting the running build ([de76aca](https://github.com/aholstenson/kvarn/commit/de76aca0bf1f73fd80e91e6e632d5e9b6407e51a))
* Add configurable pull request, commit and comment content ([531fe95](https://github.com/aholstenson/kvarn/commit/531fe951223cba9dbddce0b8b7dacce0b8ba2edd))
* Add network.host_aliases for resolving project hostnames in the VM ([32c9c3f](https://github.com/aholstenson/kvarn/commit/32c9c3f2e62b441d9110e48c88c4368543fe477e))
* Default nixpkgs dependencies to the nixos-26.05 channel ([b0e9027](https://github.com/aholstenson/kvarn/commit/b0e90272fd9ff1755ff7937b3a5f185e968cb5af))
* Drop kvarn.yml `image:` support ([684d36d](https://github.com/aholstenson/kvarn/commit/684d36d7b660bd29c41d7115f2ade96aa50f890a))
* **image:** Ship fonts in image for things like headless browsers ([97a34db](https://github.com/aholstenson/kvarn/commit/97a34db9a4ce2e446be7c482ca176417d66d5351))
* Trust the egress proxy CA in the NSS store ([63ffa70](https://github.com/aholstenson/kvarn/commit/63ffa7084abbfa3ce74b391d1a27b09d22659b45))
* Use image 0.5 range ([f70fb2b](https://github.com/aholstenson/kvarn/commit/f70fb2b525489ae84f9ed407b2807d8136284df0))


### Bug Fixes

* **runner:** Accept absolute in-workspace paths in the file tools ([fc133dd](https://github.com/aholstenson/kvarn/commit/fc133dde8d3a14d533bf87a9b4a9174aa4d1acc3))
* **runner:** Keep workspace files readable by the containers a job starts ([c9fb961](https://github.com/aholstenson/kvarn/commit/c9fb96167b5552ce51fc9642579823731a65496f))

## [0.5.0](https://github.com/aholstenson/kvarn/compare/v0.4.0...v0.5.0) (2026-08-10)


### Features

* Allow VM images up to the 0.4 line ([5fd9b6d](https://github.com/aholstenson/kvarn/commit/5fd9b6d647b652043de5143315df239e1e8c4c8c))
* **image:** Include tun in the VM image ([4019074](https://github.com/aholstenson/kvarn/commit/401907405ed6326c2a47e9c873c1721a63a1c3dd))
* Improve network allowlist and reporting of denied requests ([6ecd8bf](https://github.com/aholstenson/kvarn/commit/6ecd8bf81304505d2177f269d615ba21b9b717f0))
* Improve support for tools like Mise ([5ce16e1](https://github.com/aholstenson/kvarn/commit/5ce16e1e05d30765fd7f5081c29dc20c6d9b1346))
* Support hiding work log on PRs ([0d17a40](https://github.com/aholstenson/kvarn/commit/0d17a400fc0cdec408a216dd63241698b80dd2ad))
* Update llms-go to version supporting latest Claude models ([96a6bb7](https://github.com/aholstenson/kvarn/commit/96a6bb7e5cd3df86753dbe0f67e536a7c33138e1))


### Bug Fixes

* Move certificate management into orchestrator instead of cloud-init ([100a374](https://github.com/aholstenson/kvarn/commit/100a374096598fc02df3935f07335273a5540047))
* Submit changes the agent committed inside the VM instead of reporting "no changes" ([917e11e](https://github.com/aholstenson/kvarn/commit/917e11ece1e35e19607395b4d7d88808b1749bd3))

## [0.4.0](https://github.com/aholstenson/kvarn/compare/v0.3.0...v0.4.0) (2026-08-09)


### Features

* Allow projects to define custom modes via kvarn.yml ([eabb964](https://github.com/aholstenson/kvarn/commit/eabb96488f3ef3bae618c79e41b3c22e6395465a))
* Let each sub-agent pick a model class instead of sharing one setting ([93847b2](https://github.com/aholstenson/kvarn/commit/93847b20025aa299133a6ea7bc8acc6e71953491))
* Let job submissions carry caller metadata for record keeping ([ebe2184](https://github.com/aholstenson/kvarn/commit/ebe21840aeed9f5ae1b206696f6320b84ca441a4))

## [0.3.0](https://github.com/aholstenson/kvarn/compare/v0.2.0...v0.3.0) (2026-08-04)


### Features

* Ability to store LLM credentials in TOML config ([1db80fd](https://github.com/aholstenson/kvarn/commit/1db80fd1ef967139c0e6e1efa23aafc17bb3d32e))
* Add ability to control clone depth ([46d304f](https://github.com/aholstenson/kvarn/commit/46d304f77ba64918f7652702389c551f9a42f69c))
* Add built-in hostkeys for Git cloning ([8b2b1a7](https://github.com/aholstenson/kvarn/commit/8b2b1a7c2a3266cbc99b0ae4fe5c49175f7cb43b))
* Add cache for container images ([b80c25a](https://github.com/aholstenson/kvarn/commit/b80c25a3b6711305d7b47b9600a4a5fa5babd10a))
* Add improved job control via RPC and CLI ([0a96a7f](https://github.com/aholstenson/kvarn/commit/0a96a7f8177db06fae69b1cc65c08eea8beeb58c))
* Add local host-control socket and admin capabilities for keys ([e263ac0](https://github.com/aholstenson/kvarn/commit/e263ac0927673f2368c577b878211e15de28edea))
* Add persistent storage for sessions ([b3d7fea](https://github.com/aholstenson/kvarn/commit/b3d7fea45b3d18558ea234fbfeb5409e19e51643))
* Backfill past jobs that don't fit, bounded by aging ([2150d58](https://github.com/aholstenson/kvarn/commit/2150d58627e324197eb1a4066a2dc304e8dbea01))
* Boot VMs from a qcow2 overlay instead of copying the base image ([dbec9cb](https://github.com/aholstenson/kvarn/commit/dbec9cb940e23bd8adb3b5a88dcf140fed46462a))
* Clone full Git repositories for faster jobs ([3e545a2](https://github.com/aholstenson/kvarn/commit/3e545a2bb86ef438b62e309c4e4406e2596ed42e))
* Fix some CLI flags to make them more logical ([d8e8d6b](https://github.com/aholstenson/kvarn/commit/d8e8d6beb0d465bada14194c7207ee454fadc406))
* Idempotency support on job starts ([a8e4ecb](https://github.com/aholstenson/kvarn/commit/a8e4ecba34663de0970a215b0b182083e150fcfa))
* Improve prompt to encourage verification and thinking ([1a3c602](https://github.com/aholstenson/kvarn/commit/1a3c602b4ddf120b3dc34466a4e22dc588c1e228))
* Improve secret injection supporting bearer, basic and OAuth schemes ([9fcaa18](https://github.com/aholstenson/kvarn/commit/9fcaa183147738e459ec106fd767cc5eda4c5f0e))
* Improve VM sweeping and cleanup ([6a50c28](https://github.com/aholstenson/kvarn/commit/6a50c28ecef356e297d1b7cb85710085a38283fc))
* Install Nix 2.34.7 in the image ([b4992c5](https://github.com/aholstenson/kvarn/commit/b4992c57d5b743a2f2728c0db1c9f47780bd2851))
* Job queue can now be drained/resumed ([87629e2](https://github.com/aholstenson/kvarn/commit/87629e29c7baf7ba4509aa802a045c1a7942a2f3))
* Make plan optional in implement mode ([7d19485](https://github.com/aholstenson/kvarn/commit/7d19485d2df98b69fc935a7b0a4a2561f3cf0b36))
* Move startjob and cancel into jobs subcommand ([3b8e70f](https://github.com/aholstenson/kvarn/commit/3b8e70faa5a27ba6f9da189fdf1e387a11ec12fb))
* Order the queue by fair share and aging priority ([be30da8](https://github.com/aholstenson/kvarn/commit/be30da82fbc14c064689029ea4a8622a509392bd))
* Submitted jobs are now durable and survive restarts ([cdc7c31](https://github.com/aholstenson/kvarn/commit/cdc7c31c6fb4e33f63e3f435e9c23f9dad94bc04))
* Support bounding the job queue ([05dc7ed](https://github.com/aholstenson/kvarn/commit/05dc7ed946afbe21eff143bdbb7988be55a2fc5e))
* Support cancelling a running job ([fc0b5d3](https://github.com/aholstenson/kvarn/commit/fc0b5d3b3e6ece181a51a32f30ab9346e44189e0))
* Support capping concurrent jobs per project and per API key ([45e6fc8](https://github.com/aholstenson/kvarn/commit/45e6fc86d7e66102252213e991eaf7ac0cb3735b))
* Support for feedback runs on existing PRs ([d7d8110](https://github.com/aholstenson/kvarn/commit/d7d8110f75cf509ed5fb3ecbe593c4eb947eb693))
* Support overcommiting thin VM disks ([01fe5b0](https://github.com/aholstenson/kvarn/commit/01fe5b0574bcc6bf5eebda08b3de4e31e73fab20))
* Support relative cache paths ([d172431](https://github.com/aholstenson/kvarn/commit/d1724315f120e5e2ea479862061a4337b0890136))


### Bug Fixes

* Don't silently drop errors from Github ([9583eb1](https://github.com/aholstenson/kvarn/commit/9583eb1a35f491a3dc87b58340fbc053476817e8))
* Fail sessions when push or PR creation fails ([ddcf4b7](https://github.com/aholstenson/kvarn/commit/ddcf4b73841c6aa642f84d0aa99043831a6533e8))
* Gracefully handle panics during sandbox close ([db1a77f](https://github.com/aholstenson/kvarn/commit/db1a77fccdc58b200cc9a65b93b1f33ad948cdba))
* macOS hosts can now read the memory size properly ([7b9c316](https://github.com/aholstenson/kvarn/commit/7b9c316b801aa0a12149c2f68d634bfbf32b0730))
* Preserve file modes and symlinks when extracting VM changes ([6c1adca](https://github.com/aholstenson/kvarn/commit/6c1adcab90ff210a10f9ff6426144bd4ef2973c2))
* Re-resolve forge credentials at push time ([458b2db](https://github.com/aholstenson/kvarn/commit/458b2dbb45ee4f1977d4940253f05cf71f900379))
* Show full line-by-line output in run and test commands ([abed35a](https://github.com/aholstenson/kvarn/commit/abed35aec0ca71fe548b4d957a78a4a3402e3218))
* Write terminal session state on an uncancellable context ([54c0b57](https://github.com/aholstenson/kvarn/commit/54c0b57bcf98df442aa57fe9a65e61705430bf7c))

## [0.2.0](https://github.com/aholstenson/kvarn/compare/v0.1.0...v0.2.0) (2026-05-31)


### Features

* Ability to limit number of jobs executing based on their resource usage ([224035f](https://github.com/aholstenson/kvarn/commit/224035fcf4b831ce228133b9be5205780038f1dd))
* Add improved operating instructions for agent ([4545b54](https://github.com/aholstenson/kvarn/commit/4545b5495d69128e336da34cedeb7a38e8055f63))
* Add observability metrics and improve logging ([e87baa8](https://github.com/aholstenson/kvarn/commit/e87baa886424bda08f292e8533085f8aeca5bce3))
* Clean up orphaned VMs and limit their runtime ([261a7c5](https://github.com/aholstenson/kvarn/commit/261a7c5e960e83f00de634cd22bf08ce47ff61cb))
* Graceful shutdown of orchestrator ([ad08eea](https://github.com/aholstenson/kvarn/commit/ad08eea934a42a2468219509f145a6e23131b92d))
* Harden runner bridge against in-VM impersonation ([f3cb040](https://github.com/aholstenson/kvarn/commit/f3cb040216a832001c3b3123781c8797c096dc75))
* Improve caching layer to support lockfiles ([5d34c3e](https://github.com/aholstenson/kvarn/commit/5d34c3e2acaff8eb725c9385825e0448f012dc49))
* Improve UI for local commands ([6d00fe7](https://github.com/aholstenson/kvarn/commit/6d00fe7e42a319a0903d19f8ff107114af4f4e38))
* Protect against multiple processes changing the same file ([a91275f](https://github.com/aholstenson/kvarn/commit/a91275f9d98dbb1488cbe592d9d95960b485a78a))
* Support for per-project overrides of branch and commit info ([10e471f](https://github.com/aholstenson/kvarn/commit/10e471f043b2386d548405c36b6dd9e3eefb2e3a))
* Use commit title to create branch name ([103a639](https://github.com/aholstenson/kvarn/commit/103a639d83ce890ab4188957bed9a7bc4ec98296))
* Use reasoning effort instead of thinking tokens ([d3ce214](https://github.com/aholstenson/kvarn/commit/d3ce21414d5bb52f7af6159cc7ed661aec50d34f))
* When validation step fails ask agent to fix it ([ad2ef7e](https://github.com/aholstenson/kvarn/commit/ad2ef7e83a0ff998e25e0e816259b7e0d90d9371))


### Bug Fixes

* Avoid leaking auth rejected details over API ([d4b5f96](https://github.com/aholstenson/kvarn/commit/d4b5f961528c4a459c2dd6078e537b03c4aaaa55))

## 0.1.0 (2026-05-22)


### Features

* Ability to control max steps via config ([715ec9d](https://github.com/aholstenson/kvarn/commit/715ec9d546b0fb5a7718e34901f3173c348ab318))
* Add authentication support ([36ba446](https://github.com/aholstenson/kvarn/commit/36ba44643128fbc770a31f9146c98b67790ba577))
* Add internal task planning tools for LLM agent ([29d8371](https://github.com/aholstenson/kvarn/commit/29d8371b5e4ed6e90b8bfd9517798da357658fec))
* Add support for limiting and reporting costs ([671dafb](https://github.com/aholstenson/kvarn/commit/671dafbdf69b592d38f7d54c896f1b43664deb9e))
* Improve editing tools available to agent ([0171376](https://github.com/aholstenson/kvarn/commit/017137640cf36998d9d96215833bf364cc8336fa))
* Initial commit of proof of concept ([5cdc9fd](https://github.com/aholstenson/kvarn/commit/5cdc9fdd374fc5d1270f097206ebc9a49ad79f5e))
* Introduce support for modes ([01932fb](https://github.com/aholstenson/kvarn/commit/01932fbecf32486e36257d3a89e371c1c90296c0))
* Support for downloading image automatically ([e80e691](https://github.com/aholstenson/kvarn/commit/e80e69112dd157587b2e78119b528da9a8405d16))
* Support thinking mode and controlling output tokens ([00afb1c](https://github.com/aholstenson/kvarn/commit/00afb1cf8a55eaa830f3ee09bd8a361a69637847))


### Bug Fixes

* Raise scanner buffer limit to 1 MB in VM console readers ([046a462](https://github.com/aholstenson/kvarn/commit/046a46210febb75b0fb79aecc7af40345c26819b))
* Reap QEMU process to prevent zombies on unexpected exit ([8b93385](https://github.com/aholstenson/kvarn/commit/8b9338594ab3b262abd4797c8025bd40e48b434b))
* Seed vsock CID counter above in-use CIDs on provider init ([86640c6](https://github.com/aholstenson/kvarn/commit/86640c6d969519d5ff245763c39960a4f48a335b))
* Synchronize Session.Close() to prevent concurrent close data race ([8928e71](https://github.com/aholstenson/kvarn/commit/8928e71ac5a31ab498da8bcaf38f696dfb709b98))


### Miscellaneous Chores

* Bootstrap 0.1.0 release ([d73357b](https://github.com/aholstenson/kvarn/commit/d73357b6dab25207a83618989dbf2cac87eebd2b))
