Buzzsaw now builds with Go 1.27.5 instead of the end-of-life Go 1.24, which
no longer gets security fixes and left 48 known standard library
vulnerabilities in the shipped binary (measured with govulncheck). A weekly
govulncheck workflow now watches for new ones, and the image scan fails on
HIGH as well as CRITICAL findings.
