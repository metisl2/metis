package execution

// ApplyTransactions lets external tests inspect a discarded trial before its state is lost.
var ApplyTransactions = (*Candidate).applyTransactions
