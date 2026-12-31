# To everyone building our products

You have an extraordinary ability.

You can write in an afternoon what would have taken a team of engineers several months.

And that scares the hell out of me.

Because we're going to be tempted to build an extraordinary amount of mediocre software.

We're going to have to develop an extraordinary ability to say **no**.

## 1. Show me what they'd hate going back to

Before you tell me what you're building, show me someone doing their job today.

Where do they struggle? What do they tolerate because they've forgotten that things could be better? What ridiculous little rituals have they developed to get their work done?

Now show me how they'll do that same job with our product.

Imagine they've been using it for a month. Tomorrow morning, we take it away.

What will they miss?

That's the part I want you to make insanely great.

## 2. Bring me a decision

You can explore ten fundamentally different ways of solving a problem before lunch.

Wonderful. Do that.

Then throw nine away.

I don't want to open our application's settings and discover the ten decisions you couldn't make.

Every option we expose is potentially a decision we're asking thousands of people to make because we were unwilling to make it once.

Have an opinion. Develop some taste. Take responsibility for the result.

## 3. Understand the entire experience

I don't care which component you've been assigned.

If you're writing the database layer, understand what happens when someone presses Save.

If you're writing the API, understand what the person writing the client is trying to accomplish.

If you're writing the documentation, understand why the product needs that explanation in the first place.

The customer bought one product.

It should feel as though one person designed every part of it.

## 4. Stop making people operate computers

We finally have computers that understand language, recognize patterns, interpret intentions and can perform extraordinary amounts of work on our behalf.

And you're asking someone to fill in seventeen configuration fields?

Which of those answers do we already know?

Which could we discover?

Which could we choose intelligently?

Which questions are genuinely important enough to interrupt a human being?

Use all that intelligence we've put into the machine to give people less work.

## 5. Show me the product

When you come to a product review, bring something I can use.

Give it to me.

Then shut up.

Let me figure it out.

Watch where I hesitate. Watch what I try to touch. Watch what I assume will happen.

Every time you feel compelled to reach over and explain something, pay attention.

You've just discovered something we haven't finished designing.

## 6. Surprise me with your consideration

I want somebody using our product to occasionally stop and think:

*How the hell did they know I was going to need that?*

That requires understanding what happens thirty seconds after the feature works.

And thirty minutes afterwards.

And thirty days afterwards.

Think about what they're afraid of losing. What they'll inevitably get wrong. What they'll want to do next. What they'll wish they could undo.

That's where you'll find opportunities to make something beautiful.

## 7. Care about the parts nobody will ever see

Someone, somewhere, is going to depend on what we're building.

They'll put their work in it. Their ideas. Their memories. Perhaps their livelihood.

When something goes wrong, I want them to discover that we cared about them even when everything was working perfectly.

That's craftsmanship.

## 8. Know when you're finished

We're finished when adding something else would make the product worse.

And we're always going to have a list of wonderful things we could have added.

---

# SecondContext agent guidance

## Governing priority: useful first, shippable second

Effective 2026-11-11, conversational learning is the highest product priority.
The user has explicitly replaced the earlier release, integration, and hardening
agenda. Build a product that becomes more useful through ordinary conversation;
production readiness follows demonstrated usefulness.

This direction takes precedence over conflicting repository plans, historical
checklists, execution-record conventions, and earlier feature deferrals. Follow
the active section of [PLAN.md](PLAN.md) and the CL1–CL6 checklist in
[TODO.md](TODO.md). Later explicit user instructions can change this order.
Earlier CH, remediation, and stage checklists are background, not the next-work queue.

## Implementation order

1. **CL1 — Automatic conversational learning:** capture zero or more useful,
   dated, source-backed observations from ordinary conversations.
2. **CL2 — Natural-language retrieval and strategy:** make learned context useful
   in fresh conversations without custom people, topic, goal, or mode metadata.
3. **CL3 — Memory inspection and correction:** show, edit, forget, and pause
   learning; corrections must change subsequent answers.
4. **CL4 — Outcomes and belief updates:** learn from naturally reported results,
   paraphrases, corrections, and changing circumstances.
5. **CL5 — Meeting-note ingestion:** extend the proven learning loop to pasted
   or uploaded notes.
6. **CL6 — Shared bot/workspace knowledge:** provide common reference documents
   across users while retaining private personal memory.

CL1–CL3 form one usable milestone. Build a minimal inspector with CL1 so capture
can be checked immediately; item numbering does not justify postponing visibility
and correction until after automatic learning is made available for everyday use.
Shared knowledge is last. Do not promote it above conversational learning.

## How to choose and finish work

- Prefer the smallest complete user-visible behavior that advances CL1–CL3.
  Tie each implementation slice to its acceptance demonstration in PLAN.md.
- Do not make feature work wait for unrelated rollout, cache-economics,
  adaptive-history, benchmarking infrastructure, release-checklist, or generalized
  hardening work. Fix bugs that block the active experience or invalidate its results.
- Preserve existing working capabilities and essential correctness: subject
  isolation, explicit acceptance where used, source attribution, and effective
  correction/deletion. These are part of a useful memory product, not a new
  production-readiness program.
- Ordinary chat clients should need only endpoint, credentials, and model setup
  after learning is enabled for their account/deployment. Custom memory API calls
  or per-turn metadata must not be required. A stable authenticated identity is
  still necessary for personal recall; never infer a shared conversation from a key.
- Treat user reports, hypotheses, assistant suggestions, and completed actions
  differently. Do not learn an assistant's draft as a fact or reported outcome.
- Reuse the current services where helpful. Avoid compulsory numeric person
  scoring, scenario probabilities, or graph expansion in the basic learning path.
- Run checks appropriate to changed behavior and retain mandatory repository CI
  checks. Documentation-only planning changes need diff/link/consistency review,
  not a full runtime or deployment exercise.
- Record what works, what was verified, and what remains uncertain. A passing
  storage test is not evidence that a later answer becomes more useful.

## Repository records

AGENTS.md, PLAN.md, and TODO.md are shared, versioned guidance. Commit their relevant
updates with the work. The user explicitly authorized publishing PLAN.md, including
the existing historical records; old instructions to leave PLAN.md unstaged are
superseded. This does not authorize publishing unrelated private files or secrets.
Preserve existing edits and historical evidence. Stage intended files explicitly.
This roadmap change does not itself authorize deployment or enable new runtime behavior.
