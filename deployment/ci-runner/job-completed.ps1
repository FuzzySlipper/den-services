# Runs after each GitHub job on den-win11 (ACTIONS_RUNNER_HOOK_JOB_COMPLETED) and
# checks it out of the Resources board. See job-started.ps1.
try {
    $ErrorActionPreference = 'Stop'
    $report = @{
        host = 'den-win11'; source = 'github-actions'; state = 'completed'
        external_id = "$env:GITHUB_RUN_ID-$env:GITHUB_RUN_ATTEMPT-$env:GITHUB_JOB"
        project = ($env:GITHUB_REPOSITORY -split '/')[-1]
        url = "$env:GITHUB_SERVER_URL/$env:GITHUB_REPOSITORY/actions/runs/$env:GITHUB_RUN_ID"
        note = 'The job has ended; its run shows how.'
    } | ConvertTo-Json
    $null = Invoke-RestMethod -Method Post -TimeoutSec 5 -ContentType 'application/json' -Body $report 'http://192.168.1.5:18080/api/v1/resources/work'
    'Checked out of the Resources board.'
} catch { 'The Resources board did not take the check-out; the check-in expires by itself.' }
exit 0
