---
name: fork-merge
description: Bring a Construct-Linux fork (Orchis, Tela, Bibata, Vitals, Dash to Panel, Tiling Shell, AppIndicator, Caffeine, Clipboard Indicator, Trayscale) up to its upstream, reviewing or resolving the pull request task fork:propose opened in it. Use when asked to update, sync or rebase a fork, port or review upstream's changes, or resolve a fork's merge.
---

# Fork merge

A fork is upstream plus the fixes triaged against this stack, one commit each, on the branch
the recipe names (`gnome-51`). Each week `task fork:propose` opens a pull request in every fork
behind its upstream, from upstream's branch, and once it is merged Renovate moves the recipe's
pin. This skill is what needs judgement between the two: deciding a conflict, deciding what of
upstream's the desktop should not take, and saying why in words.

The checkouts sit beside this repository, one per repository name (`../Vitals`). Nothing here
pushes: the person does.

## Steps

1. **Merge, locally.** `gh repo clone Construct-Linux/<fork> ../<fork>` when there is no checkout;
   it adds `upstream` as a remote. In it: a clean tree on `gnome-51` at `origin/gnome-51`, then
   `git fetch upstream` and `git merge --no-ff --no-commit upstream/<its default branch>`.

2. **Judge the result.**
   - No conflict: read what came in before trusting it (`git diff --cached`). Upstream can bring
     what the fork removed on purpose (see 3).
   - Conflicts: resolve them (3).
   - Conflicts everywhere, while upstream's commits add nothing on the paths the fork never
     touched: upstream released the branch the fork was cut from, squashed. Confirm with
     `git diff HEAD upstream/<branch> -- <those paths>`; when the delta is already in the fork,
     `git merge --abort` and merge again with `-s ours`.

3. **Resolve, by these rules.** What the fork keeps is written down: the fork's README
   ("Changes from upstream") and the comment above `git-checkout` in the recipe. Read both first.
   - An **identical** commit on both sides needs nothing: git merges it.
   - **Both fixed the same thing** differently: take upstream's and let the fork's go, unless the
     fork's is right for a 51-only extension or does less work at rest (fewer reads, fewer
     signals); then keep the fork's and say why in the merge's message.
   - **Files the fork deleted** stay deleted: upstream's CI, templates, release tooling, browser
     add-ons, the builds for older shells. `git rm` them. `fork check` notes any that came back.
   - **metadata.json**: `shell-version` is `["51"]` alone, `url` is the fork's, no `version`,
     `donations` or `version-name` unless the fork kept them.
   - **The README** is the fork's.
   - A **preference for a feature the fork removed** goes with it: the rows in `prefs.ui` or
     `prefs.js`, the schema key and the settings list in `extension.js`, together.
   - A **feature upstream added** is taken when it serves the person on this desktop and costs
     nothing at rest; otherwise reverted on the branch in a commit of its own that says why.
   - Resolve only the conflicts and what they imply. Do not reformat, rename or tidy.

   After editing: `git -C ../<fork> add` each file, `task fork:check -- <recipe>`, fix what it
   lists, repeat.

4. **Commit the merge** in the fork: subject `Merge upstream <branch> into gnome-51`; the body
   says what the merge brings for the person (versions, fixes, features, in plain words), then
   each resolution and its reason. English.

5. **Stop and say what is left to the person**: `git -C ../<fork> push origin gnome-51`, which
   closes the fork's pull request as merged. Renovate's next run (the `updates` workflow, by hand
   or on Monday) opens the recipe's here.

6. **The recipe's comment**, on that pull request's branch: write the one above `git-checkout`
   anew, what upstream version this is and what the fork carries over it, each with its upstream
   issue number when there is one; why, not what. When upstream released a version, set the
   recipe's `version` to it and `epoch` to 0. The gates that follow, which this skill does not run
   on its own: `task build -- <recipe>`, `task lock`, `task disk -- -test`, `task test` reading
   `shell-startup.txt` and `idle.txt` against the last build's, and the screenshots in
   `_output/test` when a stylesheet or an icon changed.

## Reviewing what upstream has open

When asked what upstream has that the fork should take before it is merged (open issues and pull
requests), read them from the source:

```sh
gh issue list -R <owner/repo> --state open --limit 100 --json number,title,labels,updatedAt
gh pr list -R <owner/repo> --state open --limit 100 --json number,title,files,updatedAt
```

Keep what fixes a bug the desktop can hit or improves what the person sees or does; leave out
what GNOME already does, what serves other desktops or shells older than 51, and what costs size,
privacy or hardware reports. Record what was left out and why in the fork's README under
"Changes from upstream", so it is not proposed again.
