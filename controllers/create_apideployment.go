// Copyright Contributors to the Open Cluster Management project
package controllers

import (
	searchv1alpha1 "github.com/stolostron/search-v2-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func (r *SearchReconciler) APIDeployment(instance *searchv1alpha1.Search,
	tlsEnvVars []corev1.EnvVar, externalDB *ExternalDBConfig) *appsv1.Deployment {
	deploymentName := apiDeploymentName
	image_sha := getImageSha(deploymentName, instance)
	log.V(2).Info("Using api image ", "name", image_sha)

	deployment := getDeployment(deploymentName, instance)
	apiContainer := corev1.Container{
		Name:  deploymentName,
		Image: image_sha,
		Env: []corev1.EnvVar{
			newSecretEnvVar("DB_USER", "database-user", apiReadonlySecretName),
			newSecretEnvVar("DB_PASS", "database-password", apiReadonlySecretName),
			newSecretEnvVar("DB_NAME", "database-name", apiReadonlySecretName),
			newEnvVar("DB_HOST", "search-postgres."+instance.Namespace+".svc"),
			newEnvVar("POD_NAMESPACE", instance.Namespace),
		},
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      "search-api-certs",
				MountPath: "/sslcert",
			},
		},
		ReadinessProbe: &corev1.Probe{
			InitialDelaySeconds: 5,
			TimeoutSeconds:      1,
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Port:   intstr.FromInt(4010),
					Path:   "/readiness",
					Scheme: "HTTPS",
				},
			},
		},
		LivenessProbe: &corev1.Probe{
			InitialDelaySeconds: 30,
			TimeoutSeconds:      1,
			ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{
					Port:   intstr.FromInt(4010),
					Path:   "/liveness",
					Scheme: "HTTPS",
				},
			},
		},
	}
	args := getContainerArgs(deploymentName, instance)
	if args != nil {
		apiContainer.Args = args
	}
	if tlsEnvVars != nil {
		apiContainer.Env = append(apiContainer.Env, tlsEnvVars...)
	}
	env := getContainerEnvVar(deploymentName, instance)
	if env != nil {
		apiContainer.Env = append(apiContainer.Env, env...)
	}
	if externalDB != nil {
		apiContainer.Env = setExternalPostgresEnv(
			apiContainer.Env,
			externalDB,
			instance.Spec.ExternalDBInstance,
			externalDBReaderUserKey,
			externalDBReaderPasswordKey,
		)
	} else {
		apiContainer.Env = removeEnvVars(apiContainer.Env, externalDBTLSEnvVars...)
	}
	apiContainer.Resources = getResourceRequirements(apiDeploymentName, instance)
	volumes := []corev1.Volume{
		{
			Name: "search-api-certs",
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: apiSecretName,
				},
			},
		},
	}
	if useExternalDBCA(externalDB) {
		apiContainer.VolumeMounts = append(apiContainer.VolumeMounts, externalDBCAVolumeMount())
		volumes = append(volumes, externalDBCAVolume(instance.Spec.ExternalDBInstance))
	}
	apiContainer.ImagePullPolicy = getImagePullPolicy(deploymentName, instance)
	apiContainer.SecurityContext = getContainerSecurityContext()

	deployment.Spec.Replicas = getReplicaCount(deploymentName, instance)

	deployment.Spec.Template.Spec.SecurityContext = getPodSecurityContext()
	deployment.Spec.Template.Spec.Containers = []corev1.Container{apiContainer}
	deployment.Spec.Template.Spec.Volumes = volumes
	deployment.Spec.Template.Spec.ServiceAccountName = getAPIServiceAccountName()
	if getNodeSelector(deploymentName, instance) != nil {
		deployment.Spec.Template.Spec.NodeSelector = getNodeSelector(deploymentName, instance)
	}
	if getTolerations(deploymentName, instance) != nil {
		deployment.Spec.Template.Spec.Tolerations = getTolerations(deploymentName, instance)
	}

	err := controllerutil.SetControllerReference(instance, deployment, r.Scheme)
	if err != nil {
		log.V(2).Info("Could not set control for search-api deployment")
	}
	return deployment
}
