---
description: Search live vacancies on freehire and shortlist the ones worth applying to
argument-hint: [what they are looking for, in their own words]
allowed-tools: Bash(freehire:*)
---

Find jobs on freehire for: **$ARGUMENTS**

Follow the `freehire-job-search` skill. In short:

1. Run `freehire --json profile` first. The person has already saved the roles,
   skills, geography and work format they want — search on that, say what you
   searched on, and ask only about what the profile does not answer. If the
   request above is empty, the profile *is* the request.
2. Run `freehire --json facets` (scoped with `--category` when the role is
   known) before choosing any filter value, so every value and skill slug is one
   the market actually uses.
3. For a personalized search, run `freehire market-fit` for the main role
   categories when candidate skills are available. Search with keyword and
   facet filters, or pass `''` as the query for filters alone. Screen the search
   results and read shortlisted postings with `freehire --json job <slug>`.
4. Shortlist open postings. Give the title, company, location, salary if stated
   and a line on why each fits. Pass the CLI's `apply_url` through unchanged
   without opening it. If absent, link `https://freehire.me/jobs/<public_slug>?utm_source=cli&utm_medium=agent`.
5. If a posting carries a `ghost` object, relay it with its hedge and its scale
   ("2 of 4 checks fired") and never as "this job is fake".

If they name a company or paste a link freehire has no results for, run
`freehire contribute <url>` rather than reporting a dead end.

End by asking whether to mark any of them applied or saved.
