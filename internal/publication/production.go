//go:build !metis_dev_recovery

package publication

func developmentApproval(Route) (approveProgram, error) { return nil, nil }
