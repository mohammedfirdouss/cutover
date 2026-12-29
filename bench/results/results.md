| Migration | One call | One call with the list of dangers | Cutover |
|---|---|---|---|
| Add a unique index to 3,000,000 orders | broken by Attacker: Short-lived duplicate ref from an import job | broken by Attacker: Transient duplicate ref committed during the build | broken by Attacker: Chained rename collisions outlast both dedupe passes |
| Make a nullable column required on 3,000,000 orders | broken by Attacker: Long report outlives the retry budget | broken by Attacker: Long report transaction outlasts all 100 lock attempts | not measured: the model budget is used up |
| Change int to numeric on 1,000,000 orders | broken by Attacker: Larger table, long writers and a crash during validation | broken by Attacker: Settlement job locks a row in every batch of a large archive | not measured: the model budget is used up |
| Rename a column that has a check and an index, 500,000 orders | broken by Attacker: Minute-long report transaction outlasts every retry budget | not measured: the model budget is used up | not measured: the model budget is used up |
| Add a rule the live app keeps breaking, 500,000 orders | not run | not run | not run |
| Add a check constraint to 5,000,000 orders | not run | not run | not run |
| Add a required column to 1,000,000 orders | not run | not run | not run |
| Change a type and add a check together, 500,000 orders | not run | not run | not run |
| **Survived** | **0 of 4** ($1.14) | **0 of 3** ($1.10) | **0 of 1** ($3.06) |
