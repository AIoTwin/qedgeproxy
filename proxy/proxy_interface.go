package proxy

type ProxyInterface interface {
	selectServiceInstance(service *Service) *ServiceInstance
	storeLatency(service *Service, instance *ServiceInstance, latency int)
	handleInstanceAdded(serviceName string, instance *ServiceInstance)
	handleInstanceRemoved(serviceName string, instanceId string)
}
