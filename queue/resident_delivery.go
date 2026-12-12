package queue

// NewResidentDeliveryCrawlQueue is an experimental native implementation of the
// same Queue interface. Enqueue, saved outputs, retry and completion still
// commit synchronously. Only delivery ownership is resident: unfinished durable
// records remain recoverable until completion commits. The default constructor
// remains unchanged while this implementation is evaluated.
func NewResidentDeliveryCrawlQueue(params CrawlQueueParams) (Queue, error) {
	q, err := NewCrawlQueue(params)
	if err != nil {
		return nil, err
	}
	q.(*crawlQueue).residentDelivery = true
	return q, nil
}
