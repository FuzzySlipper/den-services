# Runs before each GitHub job on den-win11 (ACTIONS_RUNNER_HOOK_JOB_STARTED) and
# checks the job in on the Resources board, so whoever waits for the machine
# waits for it too. The job runs either way, and nothing here names the board:
# this output goes to a public log. ASCII only, for PowerShell 5.1.
try {
    $ErrorActionPreference = 'Stop'
    $report = @{
        host = 'den-win11'; source = 'github-actions'; state = 'running'
        external_id = "$env:GITHUB_RUN_ID-$env:GITHUB_RUN_ATTEMPT-$env:GITHUB_JOB"
        title = "$env:GITHUB_REPOSITORY $env:GITHUB_JOB at $("$env:GITHUB_SHA".Substring(0, 9))"
        owner = 'GitHub Actions'; project = ($env:GITHUB_REPOSITORY -split '/')[-1]
        url = "$env:GITHUB_SERVER_URL/$env:GITHUB_REPOSITORY/actions/runs/$env:GITHUB_RUN_ID"
        # Nothing renews the row: longer than a cold build takes.
        ttl_seconds = 5400
    } | ConvertTo-Json
    $null = Invoke-RestMethod -Method Post -TimeoutSec 5 -ContentType 'application/json' -Body $report 'http://192.168.1.5:18080/api/v1/resources/work'
    'Checked in on the Resources board.'
} catch { 'The Resources board did not take the check-in; the job runs without it.' }
exit 0
