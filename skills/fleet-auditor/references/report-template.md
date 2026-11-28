# Fleet Auditor Report Template

Reference file for Fleet Auditor. Read it when presenting audit findings (Phase 3).

Order findings by severity, then by monthly savings. Show confidence beside each finding and
leave out anything below 0.4.

```
[Fleet Auditor Results]

SYSTEMS DETECTED
- Claude Code: X runs ($Y.YY)

WASTE PATTERNS FOUND
1. [SEVERITY] Description
   Est. savings: $X.XX/month
   Fix: recommendation

2. [SEVERITY] Description
   ...

TOTAL POTENTIAL SAVINGS: $X.XX/month

Ready to act? I can:
1. Show detailed fix snippets for each finding
2. Generate the fleet dashboard for visual analysis
3. Run /token-optimizer for deeper Claude Code optimization
```

## Dollars when a price is missing

If a model's price is missing from the local pricing table, report the token waste and say the
dollar impact depends on current model pricing. Do not invent a cost.
