# An application, with the built-in Application archetype.
resource "midpoint_service" "dev_k8s" {
  name         = "dev-k8s"
  display_name = "Dev Kubernetes cluster"
  description  = "Kubernetes cluster for development."
  archetype    = "00000000-0000-0000-0000-000000000329" # Application

  # Keep the assignments operators add in midPoint, for example a role placed
  # on an org. Only the archetype and any assignment blocks here are managed.
  unmanaged_assignments = "keep"
}
